---
title: ControlPlane E2E Test Suites
quadrant: operator
---

# ControlPlane E2E Test Suites

Reference documentation for the Chainsaw E2E test suites covering the
c5c3-operator's `ControlPlane` orchestration. These suites live in
`tests/e2e/c5c3/` and exercise the full ControlPlane → Keystone chain:
infrastructure projection, per-CR credential scoping in OpenBao, the K-ORC
application-credential handoff, catalog registration, deletion orchestration,
and multi-tenant isolation.

For the reconciler architecture and sub-reconciler contracts, see
[ControlPlane Reconciler](../c5c3/controlplane-reconciler.md). For the
Keystone-level suites, see [Keystone E2E Test Suites](./keystone-e2e-tests.md).

## Overview

The `tests/e2e/c5c3/` directory holds the ControlPlane suites. Each applies one
or more `ControlPlane` CRs (`c5c3.io/v1alpha1`) and asserts operator behaviour
end to end against the live cluster. The directory is the canonical inventory;
the table below is a guide, not a count.

Unlike the Keystone suites, the ControlPlane chain additionally requires K-ORC
and the c5c3-operator (on top of the keystone-operator, OpenBao, ESO, MariaDB,
and Memcached stack). The default kind E2E wiring does not install these, so
every suite follows the repo's **belt-and-braces presence-guard pattern**: a
runtime guard probes for the required CRDs, the OpenBao
`ClusterSecretStore`, and — for the suites whose ControlPlanes must actually
converge — **running keystone-operator pods**, exiting with a SKIP line when
any of it is absent. The pod probe matters because CRDs alone no longer imply
the stack: the `e2e-operator` c5c3 matrix leg installs every CRD the c5c3
controller watches (its informers cannot start otherwise) without deploying
the sibling operators.
Because Chainsaw has no step-level skip and the shared config runs with
`failFast: true`, the guard and all assertions live in a single script step.

Setting `E2E_REQUIRE_CONTROLPLANE_STACK=true` flips the guard from SKIP to a
hard failure. The dedicated `e2e-controlplane` CI job does exactly that: it
deploys keystone-operator, c5c3-operator, and K-ORC as local dev images
(`CONTROLPLANE_OPERATORS=external`), seeds the per-CR OpenBao paths
(`CONTROLPLANE_NAME=controlplane-keystone`), and runs the
`full-controlplane-keystone` suite so broken wiring in the live chain fails
the build instead of skipping. A second step on the same job runs
`keystone-service-foreign-namespace`, which brings up a Keystone-only
ControlPlane of its own and seeds that plane's OpenBao paths itself. A third
runs `keystone-user`, the Keystone order suite: delivery of the Secret beside
the user order, its repair, a rotation, a project, a role assignment, a
catalog entry and an application credential with its scheduled rotation
ordered beside it, a refused and a frozen order, and the teardown down to the
OpenBao path. A fourth runs `keystone-service`, the
own-namespace registration suite: the round-trip, an injected K-ORC latch that
holds for a misconfiguration and is cleared for a transport failure, a rotation
through a `CredentialRotation`, a collision held until `adopt`, and deletion.
A fifth runs `healthcheck`, which asserts that a plane reports `KeystoneReady`
and `Ready` only once its Keystone API answers, and a sixth
`pod-security-restricted`, which brings a managed plane to `Ready` in a
namespace that enforces `restricted:latest`. Each of the last five runs against
a Keystone-only plane of its own. Steps seven to ten run
`admin-password-scoping`, `db-credential-scoping`, `multi-controlplane` and
`deletion-orchestration`. Each of them brings up its own planes outside
`openstack`, where the full-chain plane stays, seeds their OpenBao paths and
onboards their database-engine roles itself, and deletes its planes before the
next step starts. The ten suites run in sequence because the shared chainsaw
config sets `failFast`, so one invocation over the directories would let a
failure in any abort the others. See the
[CI workflow reference](../ci-cd/ci-workflow.md) for the job definition.

The chart-level suite `c5c3-operator-metrics` lives in
`tests/e2e/c5c3-operator/metrics/` and runs in the `e2e-operator (c5c3)` job,
which picks up that directory beside `tests/e2e/c5c3/`.

## Running the Tests

```bash
# Bring up the full stack locally (kind)
WITH_CONTROLPLANE=true CONTROLPLANE_OPERATORS=external \
  CONTROLPLANE_NAME=controlplane-keystone make deploy-infra
hack/ci-deploy-korc.sh
OPERATOR=keystone IMAGE_REPO=<registry>/keystone-operator NAMESPACE=keystone-system hack/ci-deploy-operator.sh
OPERATOR=c5c3 IMAGE_REPO=<registry>/c5c3-operator NAMESPACE=c5c3-system hack/ci-deploy-operator.sh

# Run a single suite, failing loudly if the stack is missing
E2E_REQUIRE_CONTROLPLANE_STACK=true chainsaw test \
  --config tests/e2e/chainsaw-config.yaml \
  tests/e2e/c5c3/full-controlplane-keystone/
```

Without the stack the suites skip cleanly, so `make e2e` (which runs the whole
`tests/e2e/` tree) stays safe on clusters that only carry the Keystone wiring.

The full-chain suite ends by moving the plane to the release of its
`08-patch-upgrade.yaml` (Link 8). A local run therefore needs the eight service
images of that release as well as those of the start release: kind-loaded, as the
`e2e-controlplane` job does, or pullable from ghcr.io.

## Test Suite Inventory

| Suite | CR Name(s) | Behaviour Validated |
| --- | --- | --- |
| [full-controlplane-keystone](#full-controlplane-keystone) | `controlplane-keystone` | The entire orchestration chain, link by link, through aggregate `Ready` and a live API check, and a release hop from the start release to its successor |
| [keystone-service-foreign-namespace](#keystone-service-foreign-namespace) | `cp` (ephemeral namespace) + `KeystoneService` `workflow` / `outsider` | Cross-namespace registration: an allowlisted namespace registers and authenticates with its consumer Secret, an unlisted one holds at `NamespaceNotAllowed`, de-listing freezes instead of tearing down, and a namespace assignment's role allowlist refuses and freezes the account |
| [keystone-service](#keystone-service) | `cp` (ephemeral namespace) + `KeystoneService` `workflow` / `legacy` + `CredentialRotation` `rotate-workflow` | Own-namespace registration: the round-trip authenticates through the materialized clouds.yaml, an injected terminal K-ORC error holds the account at `ServiceAccountsFailed` for a 409 and is cleared for a transport failure, a CredentialRotation rotates the password, a registration colliding with pre-existing rows holds at `ServiceCollision` / `ServiceAccountCollision` until adopt takes them over, and deletion leaves no residue |
| [healthcheck](#healthcheck) | `cp` (ephemeral namespace) | The plane holds `KeystoneReady` at `WaitingForKeystone` until the Keystone child's API probe passes, never reports `KeystoneReady` or `Ready` ahead of it, and Keystone `/v3` answers 200 on a single attempt when the plane first reports `Ready`, with the reasons and the `lastTransitionTime` order to match |
| [pod-security-restricted](#pod-security-restricted) | `cp` (ephemeral namespace) | A managed plane in a namespace labelled `enforce=restricted`, `enforce-version=latest` reaches `Ready=True/AllReady`: the owned MariaDB and Memcached carry the projected restricted security contexts, their pods run, and no event carries a PodSecurity violation |
| [keystone-user](#keystone-user) | `cp` (ephemeral namespace) + `KeystoneUser` `workflow` / `outsider` + `KeystoneProject` `workflow-project` + `KeystoneRoleAssignment` `workflow-member` + `KeystoneCatalogEntry` `workflow-dns` + `KeystoneApplicationCredential` `workflow-appcred` + `MariaDBDatabase` `workflow-db` | Keystone and database orders: a user order from an assigned namespace gets its Secret beside it with nothing that reaches OpenBao there, and a Job authenticates with it; an edited or deleted Secret returns, raising `passwordGeneration` rotates and a one-minute schedule rotates once more before it is turned off; a project is provisioned, a role and a catalog entry are refused until the entry admits them, a Job scopes a token to the project and reads the entry out of the catalog, a duplicate assignment and a colliding entry are refused; an application credential is refused without the role, then created as the user and delivered, rotated on its schedule and by hand, and the superseded credential stops working after its grace period; a database order gets its Secret, a Job writes a row with it, and a forced ESO refresh delivers a new user; an unassigned namespace holds at `NamespaceNotAssigned`, withdrawing the assignment freezes every order, and deletion revokes the database order's leases and keeps or drops its schema by `deletionPolicy`, holds the assignment on the credential order and the user on the assignment, and removes everything down to the OpenBao paths |
| [orders-target-cluster](#orders-target-cluster) | `cp` (ephemeral namespace) + the seven orders `workflow`, `workflow-project`, `workflow-member`, `workflow-dns`, `workflow-appcred`, `workflow-db`, `workflow-bus` in `orders-tenant` and `unassigned` in `orders-outsider` on the registered target `cobaltcore-target` | Orders from a namespace on a target cluster: the plane publishes Keystone, the database and the bus on NodePorts of the management node, each order on the target is delivered beside it with those addresses and nothing on the management cluster, and Jobs on the target issue a token, scope one to the project and read the catalog entry, authenticate with the application credential, write a row and open an AMQP connection; an order no entry assigns holds at `NamespaceNotAssigned`, a database order without a published address at `DatabaseNotPublished`, and the teardown follows the holds |
| [external-keystone](#external-keystone) | `controlplane-external` (+ 3 negative CRs) | External mode against an operator-free, Kolla-shaped Keystone: convergence with zero children, imports, the app-credential round-trip, no catalog pollution, a brownfield registration's round-trip, rotation and teardown, drift + rotation, `endpoint_type` detection, and zero-blast-radius deletion |
| [federated-controlplane](#federated-controlplane) | `controlplane-sso` | The end-user SSO experience: websso projection, the login page's SSO choice and domain field, the websso round trip through the gateway, and a ControlPlane-declared domain dropdown |
| [e2e-autoscaling](#e2e-autoscaling) | `cp-autoscaling` | The API autoscaler with metrics-server and the VPA: token load scales Keystone from one pod to its HPA maximum and back within 240 s, the budget admits an eviction at the minimum, every database-backed API fits its SQL connection cap at its maximum, and the opted-in workloads get their VerticalPodAutoscalers |
| [deletion-orchestration](#deletion-orchestration) | `deletion-orch` (ephemeral namespace) | ORC-teardown finalizer sequencing; deletion completes even when Keystone is already gone, and the projected Barbican registration and its label-owned K-ORC CRs leave no residue |
| [admin-password-scoping](#admin-password-scoping) | `controlplane` (ephemeral namespace) | Per-CR OpenBao-backed admin password projection |
| [db-credential-scoping](#db-credential-scoping) | `controlplane` (ephemeral namespace) | Per-CR OpenBao-backed service DB credential projection |
| [dedicated-backing-services](#dedicated-backing-services) | `cp` (ephemeral namespace) | Opt-in per-service dedicated database/cache: provisioning, ownership, sizing, and collective readiness gating |
| [sizing-profile](#sizing-profile) | `cp` (ephemeral namespace) + `SizingProfile` `sizing-<namespace>` | Sizing from a cluster-scoped `SizingProfile`: the managed backing services take the resolved sizing, a profile edit reaches them, a second cache replica brings soft anti-affinity and a budget that disabling removes again, and a deleted profile turns `SizingReady` False |
| [messaging](#messaging) | `cp` (ephemeral namespace) + `RabbitMQVhost` `workflow` / `workflow-delete` | The shared RabbitMQ bus: provisioned from `spec.infrastructure.messaging` with no service declared, owned, sized from the `Minimal` profile, gating `InfrastructureReady` on `AllReplicasReady`, and frozen against removal; a vhost order from an assigned namespace is delivered and proven with `rabbitmqctl`, its Secret is repaired, its user rotates on the schedule with both users valid during the grace period and by hand, deletion keeps the vhost under `Retain` and removes it under `Delete`, and withdrawing the assignment freezes the order |
| [dedicated-namespaces](#dedicated-namespaces) | `cp` (ephemeral namespace) | Per-service dedicated namespaces: Managed/External lifecycles, backing-service placement, ownership labels, per-namespace tenant stores, and the deletion sweep |
| [multi-controlplane](#multi-controlplane) | `controlplane-a`, `controlplane-b` | Per-CR admin-credential isolation across two tenants; rotation non-interference |
| [c5c3-operator-metrics](#c5c3-operator-metrics) | — (operator-level) | A second chart release with `monitoring.serviceMonitor.enabled` renders the ServiceMonitor, the Service it selects serves the Prometheus exposition on port `metrics` at `/metrics`, and both go away on uninstall. It runs in the `e2e-operator (c5c3)` job and needs no stack |
| env-key-material | — (operator-level) | The c5c3-operator pod in `c5c3-system` reads no Secret into env, and its manager's process environment, read from an ephemeral container by `tests/e2e/lib/assert-operator-env-clean.sh`, holds no key material. Unlike the ControlPlane suites it needs no stack: it runs on the `e2e-operator` c5c3 leg, which loads `keystone:2026.1` as the shell of the scan |
| [secret-store-scoping](#secret-store-scoping) | — (namespace-only) | Per-ControlPlane OpenBao identity via a namespaced `SecretStore`; OpenBao-enforced cross-tenant isolation |
| invalid-keystoneservice-cr | multiple (rejected) | Every `KeystoneService` CEL `XValidation` and webhook rejection path pinned to a deterministic admission failure. Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |
| invalid-keystoneuser-cr | multiple (rejected) | Every `KeystoneUser` CRD rule pinned to a deterministic admission failure (fixtures `00` to `11`); the kind has no webhook. Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |
| invalid-keystoneproject-cr | multiple (rejected) | Every `KeystoneProject` CRD rule pinned to a deterministic admission failure (fixtures `00` to `09`); the kind has no webhook. Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |
| invalid-keystoneroleassignment-cr | multiple (rejected) | Every `KeystoneRoleAssignment` CRD rule pinned to a deterministic admission failure (fixtures `00` to `15`); the kind has no webhook. Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |
| invalid-keystonecatalogentry-cr | multiple (rejected) | Every `KeystoneCatalogEntry` CRD rule pinned to a deterministic admission failure (fixtures `00` to `16`); the kind has no webhook. Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |
| invalid-keystoneapplicationcredential-cr | multiple (rejected) | Every `KeystoneApplicationCredential` CRD rule pinned to a deterministic admission failure (fixtures `00` to `16`), the rotation's duration rules included; the kind has no webhook. Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |
| invalid-mariadbdatabase-cr | multiple (rejected) | Every `MariaDBDatabase` CRD rule pinned to a deterministic admission failure (fixtures `00` to `11`), the MySQL-identifier rule for an order without `databaseName` included; the kind has no webhook. Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |
| invalid-rabbitmqvhost-cr | multiple (rejected) | Every `RabbitMQVhost` CRD rule pinned to a deterministic admission failure (fixtures `00` to `12`), the deletion-policy enum and the rotation's duration rules included; the kind has no webhook. Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |
| invalid-sizingprofile-cr | multiple (rejected, cluster-scoped) | Every `SizingProfile` marker and webhook rejection path pinned to a deterministic admission failure (fixtures `00` to `17`). Generated by its `_generate.py` and guarded by `make verify-invalid-cr-fixtures` |

## Test Suite Details

### full-controlplane-keystone

Applies one `ControlPlane` CR carrying eight services (keystone, horizon,
glance, placement, barbican, neutron, cinder, nova) and asserts the whole chain
link by link, gating each link on the previous one. It then moves the live plane
from the release of `00-controlplane-cr.yaml` to the release of
`08-patch-upgrade.yaml` and runs the authenticated checks again against the
upgraded plane (Link 8). It runs with
`spec.concurrent: false`, because the compute leg pins a node: the script labels
one node `openstack.c5c3.io/chassis=true` before it applies the ControlPlane, and
the `OVNChassis` pods that land there program the local Open vSwitch over host
paths any other chassis or metadata agent would share.

1. **Infrastructure** — owned MariaDB (`openstack-db`) and Memcached
   (`openstack-memcached`) created and owned by the ControlPlane;
   `InfrastructureReady=True`. The shared bus is referenced brownfield against a
   vhost of this suite's own on the kind broker, so no broker is projected: a
   projected broker would count against the 4 CPU / 16 GiB
   [node budget](#node-budget-link-6z) beside the kind broker the job already
   runs. `tests/e2e/cinder/broker-vhost.sh create` takes that vhost on
   `shared-rabbitmq` and renders its transport URL into the
   `controlplane-keystone-messaging` Secret; the suite's `finally` block calls
   the helper with `delete`, which tolerates a broker that is absent or
   restarting. A vhost of its own is what keeps these RPC topics out of the ones
   the parallel Cinder suites hold. The managed projection is what the
   [messaging](#messaging) suite proves.
   The suite then onboards the per-tenant OpenBao database-engine role
   (`setup-database-tenant.sh`), waits for `DBCredentialsReady=True`, and asserts
   the generator-backed ExternalSecret and engine-issued username.
2. **Keystone** — owned Keystone CR (`controlplane-keystone-keystone`) with
   the image tag derived from `spec.openStackRelease`, database/cache clusterRefs
   wired to the infra CRs, and `spec.database.credentialsMode: Dynamic`;
   `KeystoneReady=True`.

2c. **Dashboard login**: a login POST against the Horizon Service answers 302
   and sets a `sessionid` cookie. With that session, `/project/api_access/`
   answers HTTP 200: Horizon accepts the session, and uWSGI passes a request
   that carries it. The names and values of the cookies that request sends sum
   to less than 4093 bytes, Horizon's `SESSION_COOKIE_MAX_SIZE` (see
   [Session size limits](../horizon/index.md#session-size-limits)). The check
   lives in `horizon-login.sh` beside the suite and prints the size of the
   `sessionid` cookie and the total.

3. **ApplicationCredential** — owned K-ORC ApplicationCredential minted with
   `restricted: true`; `KORCReady=True`.
4. **Credential chain** — minted credential → operator Secret → PushSecret →
   OpenBao → operator-created per-CR `k-orc-clouds-yaml` ExternalSecret Ready;
   `AdminCredentialReady=True`.
5. **Catalog** — owned K-ORC Service and Endpoint, and the adopted Region
   (owner, `status.id`, description, `detach`, Available); `CatalogReady=True`.

5b. **Registrations** — one `KeystoneService` child per built-in service
   (`…-glance`, `…-placement`, `…-barbican`, `…-neutron`), each carrying that
   service's catalog entry and its service account: a managed User and Project,
   an unmanaged K-ORC Role import, and a managed RoleAssignment. Every child
   reports `Ready=AllReady`. The ControlPlane's `ServiceAccountsReady` is
   awaited later, in link 5m: it also aggregates the hypervisor operator's
   registration, which the Nova leg projects only once the Nova child is Ready.

5c. **Glance child** — owned Glance CR (`controlplane-keystone-glance`) with
   database/cache clusterRefs, an engine-issued (Dynamic) DB credential, the
   derived Keystone endpoint, the registered `glance` service user, and its
   `controlplane-keystone-glance-default` GlanceBackend against the Garage S3
   bucket; `GlanceReady=True`.

5d. **Image catalog** — owned K-ORC image Service
   (`controlplane-keystone-image-service`) plus an internal and a public
   Endpoint (`controlplane-keystone-image-endpoint-{internal,public}`). With no
   gateway in this fixture, both URLs advertise the in-cluster Glance API.

5e. **Placement child** — owned Placement CR
   (`controlplane-keystone-placement`) with database/cache clusterRefs wired to
   the infra CRs, the derived Keystone endpoint, the injected `placement`
   service user, and `spec.database.credentialsMode: Dynamic`;
   `PlacementReady=True`. Its DB credential is checked the way Keystone's is: a
   `controlplane-keystone-placement-db-credentials` ExternalSecret backed by a
   `VaultDynamicSecret` generator, with no static `data` refs, and a
   materialised Secret carrying an engine-issued username.

5f. **Placement catalog** — owned K-ORC placement Service
   (`controlplane-keystone-placement-service`) plus an internal and a public
   Endpoint (`controlplane-keystone-placement-endpoint-{internal,public}`).
   With no gateway in this fixture, both URLs advertise the in-cluster
   Placement API.

5g. **Barbican child** — owned Barbican CR (`controlplane-keystone-barbican`) on
   the Placement child's terms, plus the dedicated secret store the fixture asks
   for: an `OpenBaoCluster` reporting `Available=True`, a `BarbicanSecretStore`
   reporting `Ready=AllReady`, the AppRole Secret the barbican-operator mints
   against it, and `SecretStoresReady=AllStoresProjected` on the child;
   `BarbicanReady=True`.

5h. **Key-manager catalog** — owned K-ORC key-manager Service plus an internal
   and a public Endpoint, both advertising the in-cluster Barbican API.

5i. **OVN gate + Neutron child** — `OVNReady=True` with reason
   `OVNCentralReady`, mirroring the standalone `OVNCentral`
   (`controlplane-keystone-ovn`) the suite applies beside the ControlPlane and
   never owns. The `OVNChassis` on the labelled node follows, applied here rather
   than beside the compute leg because its pods register only against a serving
   OVN control plane, and Neutron binds a port only to a host carrying a live
   chassis row in the Southbound database. Then the owned Neutron CR
   (`controlplane-keystone-neutron`) on
   the Barbican child's terms: database/cache clusterRefs, an engine-issued
   (Dynamic) DB credential, the derived Keystone endpoint, and the registered
   `neutron` service user. On top of those it asserts the bus Secret
   `controlplane-keystone-neutron-messaging` the ControlPlane delivers and the
   child references brownfield, the `spec.ovn.centralRef` whose empty namespace
   resolved to the ControlPlane's own, and `spec.workers.deployment.replicas`
   taken from the `Minimal` profile; `NeutronReady=True`.

5j. **Network catalog** — owned K-ORC network Service plus an internal and a
   public Endpoint, both advertising the in-cluster Neutron API
   (`http://controlplane-keystone-neutron.openstack.svc:9696`).

5k. **Cinder child** — `CinderReady=True` over the owned Cinder CR
   (`controlplane-keystone-cinder`) on the Neutron child's terms:
   database/cache clusterRefs, the logical database `cinder`, an engine-issued
   (Dynamic) DB credential, the derived Keystone endpoint, the registered
   `cinder` service user, and the bus Secret
   `controlplane-keystone-cinder-messaging` it references brownfield. The DB
   credential is checked the way its peers are: a
   `controlplane-keystone-cinder-db-credentials` ExternalSecret backed by a
   `VaultDynamicSecret` reading `database/mariadb/creds/cinder-openstack`, no
   static `data` refs, a `cinder-db-creds` ServiceAccount, and a materialised
   Secret carrying an engine-issued username. On top of those it asserts what no
   peer carries: the `glanceEndpoint` and `keyManager.barbican.endpoint` of the
   sibling services, the `internalTenant` project and user IDs read off the
   registration's `status.account` rather than hardcoded, the API replica count
   taken from the `Minimal` profile, the two satellites `nfs1`
   (`CinderBackend`) and `nfsbk` (`CinderBackupBackend`) carrying the bare entry
   names and attached by `cinderRef`, and `status.volumeServices[0].host`
   reporting `controlplane-keystone-cinder@nfs1`, the host identity the volumes
   on that backend are keyed by.

5l. **Block-storage catalog** — owned K-ORC block-storage Service plus an
   internal and a public Endpoint. With no gateway in this fixture both
   advertise the in-cluster Cinder API on the project-less `/v3` path
   (`http://controlplane-keystone-cinder.openstack.svc:8776/v3`).

5m. **Nova child + its two DB chains** — `NovaReady=True` over the owned Nova CR
   (`controlplane-keystone-nova`), the widest projection of the chain: it needs
   the delivered bus Secret, the registration, two engine-issued DB credentials,
   the generated metadata shared secret, and the child's own Ready, which waits
   on the db-sync of both schemas and on five Deployments (API, metadata,
   scheduler, conductor, console proxy). The two database halves are asserted
   separately, each with its `clusterRef`, its logical name (`nova_api` and
   `nova`), its own `secretRef`, and `credentialsMode: Dynamic`; each chain is
   then checked the way its peers are, over the engine role and the ServiceAccount
   that buys its lease. On top of those the suite asserts what no peer carries:
   the metadata shared secret the ControlPlane generated (an ExternalSecret whose
   `dataFrom` names a `Password` generator, a `refreshInterval` of `0s`, and a
   value materialised under `shared_secret`), the compute contract Secret
   `controlplane-keystone-nova-compute-config` the child publishes on
   `status.computeConfigSecretRef`, and the four replica counts the ControlPlane
   sizes. With `NovaReady=True` the hypervisor operator's account
   (`hypervisorOperator: {}` in the fixture) has been provisioned too, so
   `ServiceAccountsReady` is awaited here, as `ServiceAccountsProvisioned` over
   every registration.

5n. **Compute catalog** — owned K-ORC compute Service plus an internal and a
   public Endpoint. With no gateway in this fixture both advertise the in-cluster
   Nova API on the `/v2.1` path the compute API is served under
   (`http://controlplane-keystone-nova.openstack.svc:8774/v2.1`).

5o. **The Neutron → Nova notifier leg** — the wire between the two services, and
   the one thing neither the Neutron nor the Nova link can assert alone. The
   Neutron child's `spec.nova.serviceUser` names `neutron-nova` and reads its
   password from the notifier registration's consumer Secret, and the
   `neutron-server` Deployment sources `OS_NOVA__PASSWORD` from that same Secret,
   which is where the wiring is visible since the password never reaches the
   rendered configuration. The registration behind it
   (`controlplane-keystone-neutron-nova`) reaches Ready carrying an account and
   no catalog entry, provisions the `neutron-nova` user, **references**
   `service-neutron` rather than creating it, and binds `service` **and**
   `admin`.

   The suite then applies `05-neutronmetadataagent-cr.yaml` on the chassis the
   OVN leg brought up and waits for it: the agent's `SecretsReady` gate resolves
   the shared secret the ControlPlane generated, so a Ready agent proves that
   value reaches a consumer outside the plane. The fixture names the Secret alone
   and leaves the key to the agent's defaulting webhook, the way an agent written
   by hand does, so a Ready agent also proves the generated key is the one both
   consumers default to. `06-fake-compute.yaml` follows, the nova-compute a compute
   cluster would build out of the contract Secret, and
   `tests/e2e/nova/discover-hosts.sh` runs the host discovery by hand:
   nova-scheduler places a server only on a host that also has a mapping in the
   API database, and nova-manage writes those from a 300-second periodic that is
   longer than the step can wait.

6. **Aggregate** — `Ready=True` with reason `AllReady`.

6z. **Node budget** — under `E2E_NODE_BUDGET=true`,
   `hack/ci-check-node-budget.sh` sums the effective requests of every pod on
   the kind node except the compute-node data plane and the opt-in measurement
   pods, and fails above 4000m CPU or 16Gi memory. Without the variable the
   link prints a SKIP line. See
   [Node budget (Link 6z)](#node-budget-link-6z).

6a. **Service status** — `status.services[]` reports eight entries, ready, in the
   order `setServicesStatus` emits them: keystone, horizon, glance, placement,
   barbican, neutron, cinder, nova. Every entry carries the start release, which
   is what each child reports installed; the suite polls for it for up to 120
   seconds.

6b. **Dynamic DB credential engine** — no static DB password remains at rest (the
   retired per-CR KV path is absent, AC 2/6); an engine-issued credential
   authenticates against MariaDB and is rejected after `bao lease revoke` (AC 3);
   and an unrelated lease survives another's revoke while the ControlPlane stays
   Ready (AC 4 single-tenant isolation).

7. **API reachable** — Keystone `/v3` returns HTTP 200, and a verify Job runs
   `openstack token issue` and `openstack catalog list` (using the `openstack`
   CLI bundled in the tempest image) against the materialised admin
   clouds.yaml, proving the minted, pushed, re-materialised application
   credential actually authenticates. The same Job greps the catalog for a
   placement row and calls `openstack resource class list` through the
   projected placement endpoint. That call and every round trip after it
   resolve their endpoints with the `region_name` the clouds.yaml pins, the
   lookup nova's client sections make, so each projected row has to sit in
   `spec.region`. It reads the region description back with `openstack --os-cloud
   admin region show RegionOne`, and the suite pins the Job's `OK: region
   description round-trip` line, so the value `spec.regionDescription` carries
   has to have reached Keystone. It closes with the network round trip:
   `network create cp-verify-net`, a `network show` that has to report
   `ACTIVE`, and a `network delete`. `cp-verify-net` is a logical network
   alone, written into the Northbound database by the northd running in the
   referenced central, so no chassis has to be bound for it. The block-storage
   half follows: the catalog carries a `block-storage` row, the `cinder` account
   holds `service` **and** `admin`, and four round-trips run through the
   projected Cinder endpoint. A 1 GiB volume on the `nfs1` backend reaches
   `available` (`OK: volume round-trip`). A backup of it is created, restored
   back into the same volume, and deleted (`OK: backup round-trip`). An
   encrypted volume type is created with a LUKS provider and a volume of that
   type counted into and back out of Barbican, so the key has to have reached
   the key manager and left it again with the volume (`OK: encrypted volume
   type`). Two volumes are created from one image: the first leaves a single
   `image-<id>` cache volume, and the second has to leave that count at one,
   since it clones the cached volume instead of pulling the image again
   (`OK: image-volume cache`). The internal tenant owns that volume, so the
   listing that counts it needs `--all-projects`. The suite greps the Job's logs
   for each of those four lines.

   The compute round-trip closes the Job. Exactly one nova-compute host has to
   report up, polled for a minute because the state travels over the bus on a
   periodic (`OK: compute service <node> up`). A server is then booted from a
   1 MiB raw image on an `m1.nano` flavor and a tenant network of the Job's own,
   and it has to reach `ACTIVE` on that same host
   (`OK: server cp-server ACTIVE on <node>`). Its port has to carry
   `vif_type: ovs` and a `host_id` naming the node, which is what tells a
   scheduled server from a networked one: a server whose port never bound still
   reads `ACTIVE` (`OK: port bound (ovs) on <node>`). The metadata request is
   then made by hand with the four headers a metadata agent sends, because the
   fake driver runs no guest: the correctly signed one has to return 200 with
   the server's own uuid, and one signed with a wrong secret has to return 403.
   That 403 is the half that proves the generated secret reached the compute
   side, since a metadata API configured with no secret at all answers 200 to
   both (`OK: metadata signed round-trip`). The server, the subnet, the network
   and the image are deleted again (`OK: compute round-trip`). The suite greps
   the Job's logs for each of those five lines, pinning the host to the node it
   labelled.

   Two log assertions follow the Job, on the two services the notifier wires
   together. The nova API has to have logged an `os-server-external-events` call
   answered `200`, which is the notifier reaching it; and the neutron-server log
   must carry no `network-changed … returned with failed status`, which is what a
   notifier account too narrow to resolve the instance would leave behind.

7d. **The hypervisor operator's account** — openstack-hypervisor-operator does
   not run in kind, so the suite proves what it needs from the control plane
   instead. The auth Secret `controlplane-keystone-nova-hypervisor-operator-auth`
   has to carry exactly the seven keys of the hypervisor operator's chart values;
   the script reads and prints the key names only, never the values, because
   the Secret carries a cloud-admin password. K-ORC refreshes its own service
   catalog when it meets a missing endpoint, so nobody restarts it. The script
   asserts that the pod template of `orc-controller-manager` carries no catalog
   epoch annotation of older c5c3-operator charts (see
   [K-ORC](../infrastructure/infrastructure-manifests.md#k-orc-openstack-resource-controller))
   and that every running K-ORC container started before the ControlPlane
   `openstack/controlplane-keystone` was created. A rollout, a replaced pod and a
   container restart each start a new K-ORC process, which logs in with the full
   catalog and so needs no refresh. It then applies
   `fixtures.yaml` of the example overlay
   `deploy/overlays/kind/hypervisor-operator-fixtures/` (not its `image.yaml`, so CI
   downloads no cirros image), waits up to 10 minutes for every K-ORC
   resource in that file to report `Available`, and repeats the start-time check.
   `07-hypervisor-operator-verify-job.yaml` follows, a Job that
   authenticates as the hypervisor operator's user from the auth Secret and
   prints one line per block, which the suite greps:
   - `OK: hvo catalog`: the account's token, and one scoped to `test@cc3test`,
     each carry exactly one public `compute` and one public `placement` row.
   - `OK: hvo compute services`: it enables and forces up the fake compute's
     service, lists its hypervisor and the servers on it across projects.
   - `OK: hvo aggregates`: it creates an aggregate, adds and removes the host,
     and deletes the aggregate.
   - `OK: hvo placement`: it reads the host's resource provider and its traits,
     then creates a trait and sets it on a scratch provider, which it deletes.
   - `OK: hvo test scope`: in `test@cc3test` it issues a token and finds flavor
     `1`, the public volume type `premium` and the non-shared network
     `hvo-smoke-test`.

   Neither live nor cold migration is called: the suite has one compute, and
   both check the same admin rule the services and aggregates blocks prove.

7e. **Config edit**: a merge patch sets `services.keystone.extraConfig` to
   `[DEFAULT] instance_format = controlplane-propagation` on the live plane, the
   inert, catalog-valid marker `config-pruning` also uses. `reconcileKeystone`
   projects the merged `extraConfig` onto the Keystone child on every pass, so
   within one 600-second deadline, in order: the ControlPlane's
   `status.observedGeneration` reaches the patched generation; the child's
   `spec.extraConfig` carries the marker; the child is `Ready=True` at its
   generation; the pod template names a new ConfigMap whose `keystone.conf` has
   the line; the rollout finishes; a Ready pod that mounts the new ConfigMap reads
   the line from `/etc/keystone/keystone.conf.d/keystone.conf`; and the
   ControlPlane is `Ready=True/AllReady`. A second merge patch sets the block to
   `null`. Within a second 600-second deadline the child's `spec.extraConfig` is
   empty again, the pod template names the original ConfigMap (the render is
   content-addressed, and the prune keeps the previous ConfigMap), the rollout
   finishes, and the ControlPlane is `Ready=True/AllReady` at the second
   generation. The script then prints `OK: a ControlPlane extraConfig edit reached
   the Keystone child, rolled it to <C1> and back to <C0>.`, and a missed deadline
   names its stage and the values it last read. A run that stopped between the
   two patches leaves the block on the never-deleted plane, so Link 7e first
   checks that the block is empty and otherwise stops with the `kubectl patch`
   that clears it. The image path of a ControlPlane change is Link 8's.

8a. **Release patch** — the day-2 release upgrade on the live plane. The suite
   reads both releases from its fixtures, the start from `00-controlplane-cr.yaml`
   and the target from `08-patch-upgrade.yaml`, so the hop's assertions follow
   those two files; the full list of what a release move edits is in
   [Adding a New Release](../../contributing/adding-a-new-release.md#upgrade-path).
   It applies the patch
   with `kubectl patch --type merge --patch-file`, which the webhook admits only
   for the sequential successor, and waits up to 120 seconds for the new
   generation in `status.observedGeneration`. It then reads the `nova` entry of
   `status.services` and, after it, the Nova child's `installedRelease`; an entry
   at the target beside a child below it fails the link. The two reads cannot
   race: the entry reaches the target only after the child did, and a child
   never moves back, so the later read of the child is at least as far as the
   entry.

8b. **Children** — against one 30-minute deadline, each of the seven database
   children has to report the target as `installedRelease`, with no
   `targetRelease` or `upgradePhase` left and `Ready=True` at its current
   generation (Placement and Barbican carry no `upgradePhase`). The Horizon child
   has to converge on the target image tag, `Ready` at its current generation.
   A child that misses the deadline fails with a line naming all of those fields.

8c. **Deployments** — the Deployments of each child, selected by its
   `app.kubernetes.io/name` and `app.kubernetes.io/instance` labels, finish their
   rollout within a shared 600 seconds, and every `ghcr.io/c5c3/<svc>:` image of
   their containers and init containers carries the target tag. A child without a
   Deployment, or a Deployment without a service image, fails the link.

8d. **Plane** — `Ready=True` with reason `AllReady` at the patched generation, and
   all eight `status.services` entries at the target release and ready.

8e. **Checks after the hop** — the verify Job of Link 7, the two port-event log
   checks and the dashboard login of Link 2c, with its logged-in page and its
   cookie bound, run again, from the same shell functions. The token issue
   proves that the application credential created before the hop still
   authenticates after the Keystone migration, and the server boot goes through
   the upgraded APIs. The hypervisor operator's Job of Link 7d is not rerun.

8f. **Cache sessions** — a merge patch sets
   `services.horizon.session.backend: Cache` on the ControlPlane. Within 300
   seconds the Horizon child carries the block, is `Ready` at its new
   generation and has finished its rollout with no pod left terminating. The
   ConfigMap it mounts carries the cache session engine,
   `SESSION_CACHE_ALIAS = "sessions"` and `"KEY_PREFIX":
   "horizon-sessions-e7c8fa627bdb"`. The login of Link 2c then runs once
   more: it answers 302, `/project/api_access/` answers 200, and the
   `sessionid` value has 32 characters. The link runs last, so Link 2c and 8e
   bound the signed-cookie session of the full catalog first.

The data plane stays at the start release: the fake compute and the metadata
agent are not ControlPlane children, and nova renders `[upgrade_levels]
compute = auto`, which lets a compute of the start release serve the upgraded
control plane. Control plane first is also the order an operator upgrades in.
The suite never deletes its ControlPlane, so a second run on a reused cluster
finds it at the target release, which the webhook refuses to move back. The
script stops on that before it applies anything and names the
`kubectl delete controlplane` that clears it.

The block-storage service widens this suite's presence guard. Beyond the CRDs
and operators its peers need, it requires a running cinder-operator, a
`shared-rabbitmq` broker reporting `AllReplicasReady`, and an `nfs-server`
Deployment in `openstack`: Cinder casts real RPC over the bus and mounts both of
its shares from the in-cluster export, so a cluster missing either stack brings
up no Cinder at all. `hack/deploy-infra.sh` installs neither by default, so the
cluster has to be brought up with `WITH_MESSAGING=true` and `WITH_NFS=true`,
which is what the `e2e-controlplane` job sets. Probing for them turns a missing
stack into one gated line instead of a `CinderReady` wait that burns the script
budget. The compute service widens the guard once more: it needs a running
nova-operator, and the chassis its server's port binds on needs the
`openvswitch` and `geneve` kernel modules on the runner host, which the
`e2e-controlplane` job asks for with `WITH_OVN_KERNEL_MODULES: "true"`.

The suite budgets 120 minutes for the consolidated script, 5 for its diagnostic
`catch`, and one timeout per `finally` script: 5 minutes to delete the verify
Job, 2 to release the broker vhost, and 5 for the compute leg's own footprint.
That last one first deletes the hypervisor-operator Job and the K-ORC fixtures,
while the ControlPlane's credential K-ORC deletes them through still works. It
disables the `cc3test` domain before that delete, since Keystone refuses to
delete an enabled domain and K-ORC does not disable one first. It then deletes
the fake compute, the metadata agent and the chassis in reverse order of the
apply and takes the `openstack.c5c3.io/chassis` label off every node, because
none of the three is owned by the ControlPlane and a label left standing
advertises a chassis role nothing serves. With the shared
3-minute cleanup budget the suite's ceiling is
`120 + 5 + 5 + 2 + 5 + 3 = 140` minutes. A green pass spends about 13 minutes
before Link 7e, about 4 in it and about 20 in Link 8. The waits of Link 7e are
bounded at 10 + 10 minutes and those of Link 8 at 77. Every one
of those timeouts is pinned
rather than inherited: chainsaw applies the suite's `exec` budget to each script
operation, so an unpinned `catch` or `finally` would each carry 30 minutes of
their own.

#### Node budget (Link 6z)

The full ControlPlane stack on the `Minimal` sizing profile has to fit one
4 vCPU / 16 GiB node. The kind node of the self-hosted runner is larger than
that, so a stack that outgrows the target would still schedule there. Link 6z
turns the target into a check. Right after the aggregate `Ready=True` of
Link 6, the suite runs `hack/ci-check-node-budget.sh`, which reads the cluster
and changes nothing:

- It expects exactly one node and exits 2 otherwise.
- It lists every pod on that node that is neither `Succeeded` nor `Failed`,
  across all namespaces.
- It computes each pod's effective request per resource with the scheduler's
  rule: the larger of the container sum plus the `restartPolicy: Always` init
  containers and the largest other init container, which counts together with
  the `restartPolicy: Always` init containers declared before it, plus
  `spec.overhead`. A missing request counts as 0.
- It prints one row per pod (`NAMESPACE/POD`, CPU in millicores, memory in
  MiB, sorted by CPU), then a `TOTAL` and a `BUDGET` row.
- It exits 0 within budget, and 1 with one
  `ci-check-node-budget: over budget: cpu <total>m > <budget>m` or
  `… memory <total>Mi > <budget>Mi` line per exceeded resource. It exits 2 when
  it cannot measure: a failing `kubectl`, an unparsable quantity, or no `jq`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `NODE_BUDGET_CPU` | `4000m` | CPU budget, a Kubernetes quantity |
| `NODE_BUDGET_MEMORY` | `16Gi` | Memory budget, a Kubernetes quantity |
| `NODE_BUDGET_SELECTOR` | empty (count every pod) | Label selector passed to `kubectl get pods -l`; only the pods it matches count |

The suite sets `NODE_BUDGET_SELECTOR` to
`app.kubernetes.io/name notin (ovnchassis,neutronmetadataagent,nova-fake-compute,metrics-server,vertical-pod-autoscaler)`.
Those are the OVN chassis, the metadata agent and the fake compute of the
compute leg. They stand in for a hypervisor, which lies outside a budget for
the control plane, its backing services, the operators and the platform stack.
metrics-server and the VPA recommender are the opt-in measurement pods a
`ci:measure-sizing` run installs; the default devstack the budget covers has
neither. Everything else counts, including `kube-system`, the OVN central,
the kind NFS export, the shared RabbitMQ broker and K-ORC.

The link enforces the budget only when `E2E_NODE_BUDGET=true`, which the
`e2e-controlplane` job sets on the full-chain step. That job also exports
`OPERATOR_REPLICAS=1`, so every operator runs one replica, as in the kind
devstack. Without the variable the link prints
`SKIP: node budget gate (set E2E_NODE_BUDGET=true to enforce)`, so a local run
on a busier cluster does not fail. To enforce it against a local stack, run
the suite with the variable set, or call the script directly:

```bash
NODE_BUDGET_SELECTOR='app.kubernetes.io/name notin (ovnchassis,neutronmetadataagent,nova-fake-compute,metrics-server,vertical-pod-autoscaler)' \
  hack/ci-check-node-budget.sh
```

The gate proves that the requests fit. The larger CI node does not reproduce
the CPU contention of a real 4 vCPU host.

Under the `ci:measure-sizing` label the `e2e-controlplane` job deploys with
`WITH_VPA=true` and records what a VPA recommender recommends for every
workload in `openstack` while this suite and the ones after it run
([Sizing measurement](../ci-cd/ci-workflow.md#sizing-measurement)). The
recommendations for the Minimal ControlPlane of this suite and its backing
services are the input for the Minimal profile figures
([Sizing Calibration](sizing-calibration.md)).

### external-keystone

Proves the External-mode adoption contract against a Keystone the operator does
**not** own. The fixture (`00-fixture-keystone.yaml`) in the
`brownfield-keystone` namespace is a MariaDB, a Memcached and a Keystone from
the Kolla images of OpenStack 2026.1, configured from Kolla-Ansible
`stable/2026.1` at `6b50dc55`, with no operator. The suite seeds it with the
identity data the [brownfield Kolla suite](brownfield-kolla-e2e-tests.md) seeds
(`01-fixture-seed-job.yaml`). The setup Job
(`01-fixture-catalog-setup-job.yaml`) adds a non-default admin identity (domain
`heimdall`, project `platform-admin`, user `brownfield-admin`), a duplicate
identity service, and a second region `RegionTwo` with a `public` and an
unreachable `internal` endpoint of the identity service.

Before any ControlPlane exists, the suite asserts the fixture's shape (Block 2b):

- the binary log variables of the MariaDB: `log_bin ON`, `binlog_format ROW`,
  no GTID mode, no `log_slave_updates`, `server_id 1` and `wsrep_on ON`;
- the MariaDB 11.4 series;
- the `internal` and `public` identity endpoints in `RegionOne`, without an
  `admin` one;
- one `internal` identity endpoint in `RegionTwo`, at
  `keystone-unreachable.brownfield-keystone.svc:5001`;
- a token lifetime of 86400 s;
- the hash of the null key on the seeded EC2 credential;
- the Fernet keys `0` and `1`, and no `/etc/keystone/credential-keys`.

Block 2c then runs the [Keystone Preflight](../keystone/keystone-preflight.md)
against the fixture as against a Kolla-Ansible host. `collect` reads the files
and the schema through `kubectl exec` into the `keystone` container and the
identity API through a port-forward as the bootstrap admin. `report` for
2026.1 exits 0 with three `MAPPED` token options, `EQUAL` lines for
`oslo_policy.enforce_new_defaults` and `fernet_tokens.max_active_keys`,
`UNMAPPED fernet.rotation` (the fixture runs no cron), the null key, both
identity services, both regions and the admin `admin` in `Default` with the
role `admin`. `report` for 2026.2 exits 1 with `STOP release.differs` and
writes no fragment. The fragment, merged into the Managed-mode ControlPlane of
`09-controlplane-preflight-base.yaml`, passes admission in a server-side dry
run, which creates nothing, and neither fixture password occurs in the
preflight's files.

It then drives four External `ControlPlane`s against that fixture and asserts,
in one consolidated script:

1. **Converge** — the main External CR reaches `Ready=True/AllReady` with **zero**
   MariaDB/Memcached/Keystone/Horizon children; the skipped sub-reconcilers report
   `ExternallyManaged` and Horizon reports `HorizonNotManaged`.
2. **Imports resolve** — `KORCReady=ApplicationCredentialMinted`,
   `CatalogReady=CatalogImported`, and `status.catalog.imports` holds five
   imports. The identity Service, the `Region` import and the `public` and
   `internal` Endpoints resolve with OpenStack ids, and the `admin` Endpoint
   import stays unresolved. The `Region` import resolves to `RegionOne`, and the
   `public` Endpoint import to the `RegionOne` row of the two `public` identity
   rows.
3. **App credential** — minted against the external Keystone, present at the per-CR
   OpenBao path with the ESO `managed-by` stamp and in a materialised clouds.yaml
   targeting the external API; a verify Job authenticates a client with it.
4. **No pollution** — once the ControlPlane has converged, the external services,
   endpoints, domains, roles, regions, users and projects are byte-identical to a
   pre-recorded baseline.
5. **Brownfield registration** — the `nova` `KeystoneService` (a `compute` catalog
   entry with two endpoint rows, an account in `heimdall` holding the `service`
   role) reaches `Ready=True/AllReady`. Its consumer Secret `nova-credentials`
   authenticates a verify Job against the external API, and `catalog show nova`
   carries the registered row. The admin-side inventory gained the service, the
   two endpoints, the user and the project the registration declared, and nothing
   else. A `CredentialRotation` then rotates the account password: the new one
   authenticates, the old one is rejected, and the verify Job re-runs on the
   rotated Secret. Its teardown takes those rows back out again.
6. **Drift + rotation** — changing the external admin password without updating the
   Secret makes a forced re-mint fail loudly (a documented drift reason, no
   remediation); updating the Secret then drives a hash-driven re-mint to a fresh
   credential, and the old application credential is invalid.
7. **endpoint_type detection** — a ControlPlane pinned to the `internal`
   interface of `RegionTwo`, whose row points at a Service that selects no pod,
   fails loudly with a `KORCReady` or `CatalogReady` message that names
   `keystone-unreachable` (never a silent-empty import), while `public`
   converges.
8. **Negative paths** — a wrong password yields a distinct `AuthenticationFailed`
   condition; an ambiguous identity catalog fails with `CatalogFailed`.
9. **Zero blast radius** — deleting the main CP revokes the app credential, removes
   the OpenBao-backed Secrets, emits `ORCTeardownComplete`, leaves the external
   users/domains/regions/catalog bit-for-bit identical to the baseline, and the fixture
   keeps serving tokens.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-external-keystone`. It has its own
dedicated `e2e-external-keystone` CI job (see the
[CI workflow reference](../ci-cd/ci-workflow.md)).

### deletion-orchestration

Covers the `c5c3.io/orc-teardown` finalizer. Drives a ControlPlane to Ready,
initiates deletion, then deletes the projected Keystone CR so K-ORC can no
longer revoke the admin credential against a live API. Asserts that
ControlPlane deletion still **completes** within a window larger than the
bounded stall deadline (`orcTeardownDeadline`, 7m): the finalizer waits,
then force-removes the stuck `openstack.k-orc.cloud/*` finalizers. Also
asserts the projected Keystone, MariaDB, Memcached, and all six K-ORC CRs are
garbage-collected, the Warning `ORCTeardownStalled` was emitted, and
`ORCTeardownComplete` was not. Before the teardown it checks that the projected
`deletion-orch-barbican` `KeystoneService` and at least one K-ORC CR carrying its
`c5c3.io/keystoneservice-name` label are standing. Once the ControlPlane is gone
it asserts that the `KeystoneService` and every K-ORC CR carrying that label are
gone, which is what the force-release on the Keystone-gone path produces.

The plane runs alone in chainsaw's ephemeral namespace. The suite seeds its
admin-password path with `write-bootstrap-secrets.sh` before the apply. Once
`InfrastructureReady` and the MariaDB are Ready it runs
`setup-database-tenant.sh`, which onboards the Keystone and the Barbican
database-engine roles because Barbican shares the managed database, and only
then waits for `Ready`.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it
tenth. It is the tenth chainsaw step of the `e2e-controlplane` CI job,
reporting as `chainsaw-report-deletion-orchestration`.

### admin-password-scoping

Asserts that `reconcileAdminPassword` projects a per-ControlPlane,
OpenBao-backed admin password: an owned ExternalSecret
`controlplane-keystone-admin-credentials` that reads through the per-tenant
`SecretStore` `openbao-tenant-store` and whose `password` remoteRef reads the
per-CR OpenBao key `bootstrap/{namespace}/controlplane-keystone/admin`, plus the
materialised Secret of the same name. `{namespace}` is the suite's ephemeral
namespace, where it applies the ControlPlane `controlplane`. The path is
keystone-name scoped so it matches the keystone-operator's scheduled
admin-password rotation PushSecret, which reads and writes the same key.

The suite seeds that key itself with `write-bootstrap-secrets.sh` before the
apply. It also onboards the plane's database-engine role with
`setup-database-tenant.sh` once `InfrastructureReady` and the MariaDB are
Ready: `reconcileAdminPassword` runs after `reconcileDBCredentials`, which
waits for that role, so the admin-password ExternalSecret is projected only
after it.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it
seventh. It is the seventh chainsaw step of the `e2e-controlplane` CI job,
reporting as `chainsaw-report-admin-password-scoping`.

### db-credential-scoping

Onboards the per-tenant OpenBao database-engine role
(`setup-database-tenant.sh`) and asserts that `reconcileDBCredentials` projects a
per-ControlPlane, DYNAMIC (engine-issued) DB credential: a `VaultDynamicSecret`
generator reading `database/mariadb/creds/keystone-{namespace}`, an owned
`ExternalSecret` `controlplane-keystone-db-credentials` drawing from that
generator via `dataFrom.sourceRef.generatorRef` (no static Data refs), a
`keystone-db-creds` ServiceAccount, and a materialised Secret carrying an
engine-issued username (not the static `keystone` user). The stage-(a) static
per-CR KV seed is retired (#439).

The suite applies the ControlPlane `controlplane` in its ephemeral namespace,
so `{namespace}` is that namespace. It seeds the plane's admin-password path
with `write-bootstrap-secrets.sh` before the apply, and it waits for
`InfrastructureReady` and then the MariaDB before it onboards the role.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it
eighth. It is the eighth chainsaw step of the `e2e-controlplane` CI job,
reporting as `chainsaw-report-db-credential-scoping`.

### dedicated-backing-services

Asserts the opt-in per-service
[dedicated backing services](../c5c3/controlplane-crd.md#dedicatedbackingservices):
a `ControlPlane` whose Keystone service takes a dedicated database **and** cache
and whose Horizon dashboard takes a dedicated cache. It proves a dedicated
instance carries the shared block's lifecycle — it is provisioned as a `MariaDB` /
`Memcached` child, owned with a **controller owner reference and
`blockOwnerDeletion`** (the mechanism that tears it down with the ControlPlane),
sized from its **own** `replicas` / `storageSize`, and gates `InfrastructureReady`
so the consuming service waits for the database it actually talks to.

The fixture's **shared** block is brownfield, so the ControlPlane provisions
nothing for it: the exact set of `MariaDB` / `Memcached` CRs in the namespace *is*
the dedicated set, which the suite asserts as an exact set rather than a superset
— the proof that a service which opted out no longer gets the shared instance.

Unlike the sibling suites it runs in **chainsaw's ephemeral namespace** with a
ControlPlane of its own (`cp`) rather than reusing the canonical `openstack` one.
Two contracts rule that out: the webhook permits one ControlPlane per namespace,
and the shared↔dedicated presence flip is frozen on a live CR, so the dedicated
declaration cannot be patched onto the pre-existing shared ControlPlane — it has
to be created with it.

The suite's presence guard probes every CRD the ControlPlane controller
watches (the Keystone, KeystoneIdentityBackend, Horizon, and K-ORC kinds
alongside the ones asserted): a controller-runtime informer for a kind whose
CRD is absent never syncs, so on a cluster missing any of them the operator's
elected leader dies on the cache-sync timeout and the reconciler this suite
drives never runs at all.

The projected-child assertions (the Keystone child pointing at the dedicated
instances, with `credentialsMode: Static`) are deliberately not part of the
suite: reaching the Keystone projection requires the DB-credential and
admin-password machinery to converge, which needs OpenBao seeded for the
ControlPlane's namespace — and this suite runs in an ephemeral namespace by
design. They are hard-asserted in the envtest scenario
`TestIntegration_DedicatedBackingServices`, which runs against the real CRD
schema and webhook on every PR.

### sizing-profile

Asserts sizing from a cluster-scoped
[`SizingProfile`](../c5c3/controlplane-crd.md#sizingprofile). The script
creates a profile of base `Minimal` named `sizing-<namespace>` and a
`ControlPlane` that references it and gives Keystone a dedicated managed
database and cache stating no replica count and no volume size. It asserts that:

- the defaulting webhook stored the profile's database sizing (`replicas: 1`,
  `storageSize: 512Mi`) on the dedicated database block;
- the dedicated MariaDB runs one replica with `Minimal`'s 1Gi memory limit, the
  dedicated Memcached takes the 96Mi one, and `SizingReady` is `True`;
- patching the profile's `cache.resources` to a 192Mi limit reaches the
  Memcached within 60 s, through the watch the controller keeps on the kind;
- patching the profile's `cache.replicas` to 2 gives the dedicated Memcached two
  replicas, `spec.highAvailability.antiAffinityPreset: soft` and
  `spec.highAvailability.podDisruptionBudget.maxUnavailable: 1`, and the
  memcached-operator creates the PodDisruptionBudget named like the Memcached
  with `maxUnavailable: 1`. The cache default is `Preferred`, so both pods still
  schedule on one kind node;
- patching the profile's `cache.podDisruptionBudget.enabled` to `false` deletes
  that PodDisruptionBudget within 120 s, removes the budget from the Memcached,
  and keeps the `soft` preset;
- deleting the profile turns `SizingReady` `False` with reason
  `SizingProfileNotFound`;
- the `c5c3-operator` release in `c5c3-system` exports its reconcile families
  (second step): `tests/e2e/lib/assert-operator-metric-families.sh` reads every
  pod of the release, finds a `c5c3_operator_reconcile_duration_seconds_count`
  sample for `sub_reconciler="Sizing"` and the `Sizing` error the profile's
  deletion caused, counted under `condition_type="SizingReady"`, and no error
  labelled `condition_type="UNKNOWN"`. The families carry no per-CR label, so
  they outlast the ControlPlane the first step deletes. The first step creates
  the ConfigMap `sizing-profile-ran` once its presence guard passes, and the
  second step prints a `SKIP:` line and exits 0 without it.

It follows the dedicated-backing-services suite: an ephemeral namespace, a
brownfield shared block that provisions nothing, and one guarded script step
for the sizing assertions whose presence guard also probes
`sizingprofiles.c5c3.io`. The profile is
cluster-scoped, so the namespace teardown never reaps it; the script deletes the
ControlPlane first and the profile last on every exit path.

### messaging

Asserts the shared
[RabbitMQ message bus](../c5c3/controlplane-crd.md#messagingspec): a
`ControlPlane` that declares `spec.infrastructure.messaging` in managed mode
(`clusterRef: cp-rabbitmq`) and **no service at all**
(`services: {}`). A broker that appears can only come from the messaging block
itself, which is the distinction the suite exists to pin: a database and a cache
follow the services that consume them, the bus does not.

The fixture's shared database and cache are **brownfield**, addressing
`.invalid` endpoints nothing dials. A brownfield block provisions nothing, so the
`RabbitmqCluster` is the only backing-service instance in the namespace and the
suite asserts that as an **exact set** (no `MariaDB`, no `Memcached`).

What it checks on a live cluster:

- the `RabbitmqCluster` `cp-rabbitmq` exists;
- it carries a **controller owner reference with `blockOwnerDeletion`** from the
  ControlPlane, the teardown contract the sibling dedicated-backing-services
  suite pins for MariaDB and Memcached;
- its `spec.replicas` is `1`, taken from the fixture's `Minimal` profile;
- it reaches `AllReplicasReady=True` within 600s. The RabbitMQ Cluster Operator
  publishes no `Ready` condition, so this is the condition the reconciler gates
  on as well;
- `InfrastructureReady` then flips to `True` with reason `InfrastructureReady`
  within 180s;
- dropping the **managed** messaging block from the live ControlPlane is
  **rejected** by the webhook. This is the managed half of the one-way add, and
  this is the only suite with a live managed bus to assert it against; the
  brownfield half (also *rejected*, so the mode freeze cannot be laundered into a
  two-step flip) lives in the `invalid-cr` messaging-freeze wave.
- deleting the ControlPlane tears the broker down through the operator's own
  path: the `RabbitmqCluster` goes with its owner, the operator labels the pod
  `skipPreStopChecks`, and no broker pod remains. The suite does this itself
  instead of leaving it to chainsaw's namespace cleanup. On Kubernetes >= 1.33
  the namespace controller deletes pods first and revisits the namespace only
  after half the longest pod `terminationGracePeriodSeconds` it found, which is
  about 3.5 days for a broker pod at the operator's default of 604800s, so a
  namespace deleted around a live broker wedges with the ControlPlane never
  deleted.

It runs in **chainsaw's ephemeral namespace** with a ControlPlane of its own
(`cp`) for the reasons the dedicated-backing-services suite gives, plus one of
its own: managed messaging is a one-way add on a live CR, so the declaration
cannot be patched onto the canonical `openstack` ControlPlane and then unwound.

The presence guard probes the CRD set the sibling suite probes plus
`rabbitmqclusters.rabbitmq.com`, and SKIPs when any is absent
(`E2E_REQUIRE_CONTROLPLANE_STACK=true` turns the SKIP into a hard failure). The
RabbitMQ leg earns its place: the c5c3 operator watches that kind behind a
discovery gate, so a cluster without the rabbitmq-cluster-operator admits the
fixture and then parks the ControlPlane at `InfrastructureReady=False` with
reason `RabbitMQError`. Probing the CRD turns that into a SKIP instead of a
doomed wait for a broker the cluster can never create.

The suite also carries the [RabbitMQVhost](../c5c3/rabbitmqvhost-crd.md) proof,
because it is the one suite with a live managed bus. The fixture assigns the
namespace `${NAMESPACE}-tenant`, and once the bus is ready five order legs run,
proved with `rabbitmqctl` in `cp-rabbitmq-server-0`:

- **ORDER 1**: the plane reports `ESOTenantStoreReady`, and the order
  `workflow` (three-minute schedule, one-minute grace period) reaches `Ready`
  within 600s with `VhostProvisioned` and `Delivered`. Its vhost matches
  `workflow-<8 hex>`, its user is `<vhost>-v1`, one Vhost, User and Permission
  carry its labels, the backup path matches
  `openstack/rabbitmq/<namespace>/workflow-<8 hex>-vhost/credentials` and holds a
  live value, and the owner's namespace holds no store, certificate, ESO object
  or ServiceAccount besides `default`. The delivered `transport_url` is the
  other five keys assembled, with the host and port of the default-user Secret;
  the broker authenticates the user and lists `.*` three times on the vhost
  alone.
- **ORDER 2**: an edited `password` and a deleted Secret come back within 120s
  with the owner reference.
- **ORDER 3**: `status.passwordGeneration` reaches 2 within 300s; during the
  grace period both users authenticate, two Users carry the labels and the
  Secret carries the successor; within 180s after
  `status.previousPasswordDeleteAt` one User remains and the superseded user is
  refused. With `interval: 0s` a raised `passwordGeneration` rotates within 120s
  and `status.nextRotation` is absent.
- **ORDER 4**: deleting `workflow` returns within 120s, removes every labelled
  child, the delivered Secret and the backup key in OpenBao (data and metadata),
  and leaves the vhost on the broker (`Retain`). `workflow-delete`
  (`deletionPolicy: Delete`) reaches `Ready` within 300s and its vhost is gone
  from the broker once its deletion returns.
- **ORDER 5**: withdrawing the namespace assignment freezes a re-created
  `workflow`, which reattached to the retained vhost, on `NamespaceNotAssigned`
  within 120s with its Secret kept; restoring the entry returns it to `Ready`,
  and it is deleted before the plane.

The guard therefore probes `rabbitmqvhosts.c5c3.io`, the three Messaging
Topology Operator kinds and the shared OpenBao as well. The two rotation waits
add about 8 minutes and the other legs about 6, so the suite's `exec` budget is
35 minutes.

Two things are left unasserted on purpose. **Consumer wiring** is one: no service
reads the bus yet, so the suite stops at the provisioned, owned, sized, ready
broker and the orders on it, and the transport-URL projection into a service's
oslo.messaging config lands with the first consumer. **Pod resources** are the other: the `Minimal`
profile sizes the broker at 815m CPU and 1Gi per pod, limited at 1Gi,
instead of the operator's default of 1 CPU and 2Gi, and the PVC stays at the
operator's 10Gi. A pod that will not schedule on the CI node is a finding to
report; the fixture stays as it is.

### dedicated-namespaces

Asserts per-service
[dedicated namespaces](../c5c3/controlplane-crd.md#service-namespaces): a
`ControlPlane` that places its Keystone service in an operator-owned (`Managed`)
namespace and its Horizon dashboard in a pre-existing (`External`) one. It proves
the placement and lifecycle contract on a live cluster:

- `NamespacesReady` goes `True` once the `External` namespace (pre-created by the
  test) is present and the `Managed` one has been created by the operator;
- the `Managed` namespace carries the ownership labels plus
  `app.kubernetes.io/managed-by`; the `External` namespace is left **unlabelled**;
- the one shared `spec.infrastructure` block materializes its backing services in
  **each service's** namespace — a `MariaDB` and `Memcached` in the Keystone
  namespace, a `Memcached` in the Horizon namespace — each carrying the ownership
  labels and **no owner reference** (Kubernetes forbids a cross-namespace one),
  and nothing in the ControlPlane's own namespace;
- a per-tenant `openbao-tenant-store` `SecretStore` is provisioned in every
  namespace the ControlPlane occupies;
- a `KeystoneService` placed in the `Managed` Keystone namespace is admitted
  without an allowlist entry and parks at
  `AccountReady=False/WaitingForAdminCredential`, since the suite never seeds
  OpenBao; `CatalogReady` reads `True/CatalogNotDeclared`, no consumer Secret is
  delivered into that namespace and no K-ORC child is projected for it, and the CR
  is released within 180 s of the ControlPlane's deletion;
- on deletion the cross-namespace children are torn down explicitly (no GC
  cascade reaches them), the `Managed` namespace is deleted, and the `External`
  namespace **survives** with its ControlPlane residue swept.

Like the sibling dedicated-backing-services suite it runs in **chainsaw's
ephemeral namespace** with a ControlPlane of its own, deriving the two service
namespaces from it: the namespace-assignment fields are frozen after creation and
a service namespace is a tenant key admission reserves to one ControlPlane, so the
suite cannot reuse the canonical `openstack` ControlPlane. It carries the same CRD
presence guard and `E2E_REQUIRE_CONTROLPLANE_STACK` escalation.

The credential material and the projected Keystone child sit behind the
OpenBao-seeded DB-credential / admin-password machinery this ephemeral suite
cannot reach; the full cross-namespace readiness (the credential ExternalSecrets,
the projected child, the OpenBao path re-keying) is hard-asserted in the envtest
scenario `TestIntegration_DedicatedNamespaces` on every PR. The registration's
credential delivery into the dedicated namespace waits on the same unseeded admin
credential, and that scenario asserts it too.

### multi-controlplane

Brings up two ControlPlanes in two namespaces (`tenant-a/controlplane-a`,
`tenant-b/controlplane-b`), onboards each tenant's distinct database-engine role,
and asserts admin-credential isolation (each CR's minted admin application
credential lands on a distinct per-CR path with different material; rotating only
tenant-a's credential leaves tenant-b unchanged) **and** dynamic DB-credential
isolation: the two tenants draw from distinct per-tenant roles, and revoking
tenant-a's DB leases by prefix stops tenant-a's credential from authenticating
while tenant-b's still authenticates and tenant-b stays Ready (AC 4). The
revoke runs last, after the rotation: it drops the database user tenant-a's
Keystone logs in with, and the rotation needs a database write in that
Keystone.

The suite seeds both identities' admin-password paths with one
`write-bootstrap-secrets.sh` call before the applies, and it waits for each
plane's `InfrastructureReady` and then its MariaDB before it onboards the
tenant. Its own `bao` calls read the root token from a file staged inside
`openbao-0` under a name that carries the run's namespace. A file whose size
differs from the token's length fails the staging with
`could not stage the OpenBao root token in openbao-0`. The ServiceAccount
token, the client token and both tenants' database passwords reach `openbao-0`
or the probe pod on stdin. `write-bootstrap-secrets.sh` and
`setup-database-tenant.sh` still pass the root token to `kubectl exec` as an
argument, so the suite unsets `BAO_TOKEN` after its last call to them.
Chainsaw does not delete `tenant-a` and `tenant-b`, because the fixtures
create them, and the fixtures label both `c5c3.io/e2e-suite: multi-controlplane`.
The suite refuses to run when either namespace exists already, and its finally
block deletes the ControlPlanes and then the namespaces that carry the label,
and prints an `OK:` or `WARN:` line for each.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it
ninth. It is the ninth chainsaw step of the `e2e-controlplane` CI job,
reporting as `chainsaw-report-multi-controlplane`.

### secret-store-scoping

Exercises the half of the per-ControlPlane secret-store feature (#605) that unit
and integration tests cannot reach: the **live OpenBao identity** a ControlPlane
gets through a namespaced `SecretStore`, and OpenBao's own enforcement of
cross-tenant isolation. Running in the ephemeral test namespace, the suite:

1. runs `setup-eso-tenant.sh <namespace>`, which provisions the tenant
   `ServiceAccount` (`eso-tenant-auth`), the cert-manager mTLS `Certificate`, and
   the namespaced `SecretStore` (`openbao-tenant-store`);
2. asserts that `SecretStore` reaches `Ready=True` — proving the `eso-tenant`
   auth role, the `eso-tenant` templated policy, and mTLS actually authenticate
   the per-tenant identity against OpenBao;
3. mints a token from the tenant's `eso-tenant-auth` ServiceAccount, logs in as
   the `eso-tenant` role, and proves the token can read **its own** namespace's
   Keystone key path but is **denied** on a foreign namespace's path — the
   templated-policy isolation that replaces the naming convention;
4. logs in as the shared `eso-management` role and proves it is **denied** both
   read and write on a Keystone key path (#606 retired the `push-*` write
   policies and dropped `eso-management`'s `openstack/keystone/*` read) while
   still reading the retained shared `bootstrap/*` subtree;
5. applies an `ExternalSecret` referencing the shared `openbao-cluster-store`
   from the non-allow-listed ephemeral namespace and proves it never goes
   `Ready`, because #606 restricted the cluster store with `spec.conditions`;
6. drives the **never-seeded first-push** round-trip on a per-CP app-credential
   path (`openstack/keystone/{ns}/{cp}/admin/app-credential`, the shape the
   External-mode round-trip uses) through the operator-default tenant store:
   the first `PushSecret` creates the leaf and ESO stamps
   `managed-by=external-secrets` itself (the managed-by guard's inverse), a
   read-back `ExternalSecret` materialises the exact value, and
   `DeletionPolicy: Delete` makes ESO remove the key from OpenBao, data and
   metadata, through the `eso-tenant` delete grants —
   with zero seeded state and nothing per-CP beyond the one-time cluster
   bootstrap.

The ControlPlane→Keystone/Horizon projection and the `SecretsReady` gating are
covered by the c5c3 operator integration test
(`TestIntegration_SecretStoreRefProjectedAndGated`), so this suite focuses on the
behaviour only a live OpenBao can prove. It SKIPs cleanly when the stack — or the
`eso-tenant` role (bootstrap predating #605) — is absent.

### keystone-service-foreign-namespace

Exercises the one thing the `KeystoneService` CRD exists for and no other suite
reaches: registering a service from a namespace the ControlPlane does not own.
Three mechanisms have to agree, and each looks healthy on its own while the
combination is broken. The ControlPlane's allowlist
(`spec.korc.serviceRegistrations.allowedNamespaces`) decides which namespaces may
register. The tenant store the ControlPlane provisions into an admitted namespace
carries the credentials back out. The KeystoneService controller projects the
K-ORC children into the ControlPlane's namespace, beside the admin credential
K-ORC authenticates them with, and delivers only the consumer Secret into the
registration's own namespace.

The suite runs four legs against a live Keystone, OpenBao, ESO and cert-manager:

1. **Positive**: an allowlisted namespace registers a catalog entry and an
   account. Its tenant-store trio appears, the seven projected K-ORC children
   reach `Available` in the ControlPlane's namespace, the consumer Secret
   `workflow-credentials` is materialised with its `password` and `clouds.yaml`
   keys, and a Job in that namespace runs `openstack token issue` and
   `openstack catalog show workflow` with it. Authenticating is what separates a
   delivered Secret from a correct one.
2. **Negative**: a `KeystoneService` in a namespace the allowlist never carries
   holds at `NamespaceNotAllowed` on both blocks, so its `Ready` reads
   `False/NotAllReady`, with nothing projected in either namespace and a
   condition message naming the field that would admit it. The check repeats after a settle, so a projection still in
   flight cannot pass as none.
3. **Freeze**: removing the namespace from the allowlist flips its registration
   to `NamespaceNotAllowed` while the consumer Secret, the Keystone user and the
   tenant store all stay. That is decision D9: the allowlist is an admission gate,
   not a revocation tool, and an edit to it can never strand a running service.
   Re-listing the namespace recovers the registration.
4. **Roles**: a `spec.namespaceAssignments` entry for the tenant namespace that
   lists only `member` refuses the `service` account with
   `AccountReady=False/RoleNotAllowed`. `CatalogReady` stays `True`, the consumer
   Secret and the Keystone user stay, and `status.namespaceAssignments[0]`
   reports the namespace as existing on a reachable cluster with
   `allowedRoles: [member]`. Listing `service` returns the registration to
   `Ready=True`. A second entry naming the unregistered cluster
   `e2e-no-such-cluster` turns `NamespaceAssignmentsReady` to
   `False/TargetClusterUnavailable` and the plane's `Ready` False, while the
   tenant entry, narrowed back to `member`, refuses the account again. Removing
   the field returns the plane to `NoNamespaceAssignments` and `Ready=True` and
   lifts the refusal: the account returns to `AccountProvisioned` and the
   registration to `Ready=True`.

Its ControlPlane is its own. The webhook admits one ControlPlane per namespace,
and the canonical `controlplane-keystone` belongs to the full-chain suite, so this
one runs a Keystone-only plane named `cp` in the ephemeral test namespace. A
managed plane outside `openstack` needs two OpenBao prerequisites that
`deploy-infra` seeds only for the identity it was given: the Model B admin
password at `bootstrap/{namespace}/{controlplane}-keystone/admin` and the
database-engine role behind the dynamic DB credential. The suite seeds both with
the same scripts the deploy stack runs (`write-bootstrap-secrets.sh` with
`KORC_CONTROLPLANES` pointing at its own identity, then `setup-database-tenant.sh`).
Everything else the plane needs in its namespace is operator-projected or
cluster-scoped.

The teardown is part of the contract rather than cleanup: deleting the
registration has to reach Keystone through K-ORC, drop the consumer Secret with
its ExternalSecret, and let the plane collect the tenant store once the namespace
holds no registration. Deleting the plane itself has to finish with the projected
Keystone gone and no `OpenBaoCleanupStalled` or `KeystoneTeardownStalled` event
in the namespace. The suite leaves the Keystone to the ControlPlane's finalizer,
which deletes it and waits for its OpenBao cleanup before it releases (see
[Owner-ref / GC model](../c5c3/controlplane-reconciler.md#owner-ref-gc-model)).

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it after
the full-chain suite. It is the second chainsaw step of the `e2e-controlplane` CI
job.

### keystone-service

Covers the registration form every built-in service will use: a `KeystoneService`
in the ControlPlane's own namespace, which needs no allowlist entry. Register,
rotate, collide loudly, delete cleanly: each behaviour is unit-tested on a fake
client and again in envtest with K-ORC as schema, and neither of those sees
Keystone, OpenBao, ESO or cert-manager. No other e2e asserts `ServiceCollision`
or `ServiceAccountCollision`.

Five legs run against the live stack:

1. **Round-trip**: `workflow` declares both blocks with
   `controlPlaneRef.namespace` unset and reaches `Ready=True/AllReady`,
   `CatalogReady=CatalogRegistered`, `AccountReady=AccountProvisioned`. Seven
   K-ORC children named `workflow-<hash>-registration-<discriminator>` reach
   `Available` in the plane's namespace, each carrying a controller owner
   reference to the CR, which the suite asserts. The consumer
   Secret `workflow-credentials` is materialised with its `password` and
   `clouds.yaml` keys, the OpenBao leaf under
   `openstack/keystone/{namespace}/workflow/service-accounts/credentials` carries
   the same password, and a Job authenticates with the Secret and shows the
   catalog row. The plane reports
   `ServiceAccountsReady=NoServiceRegistrationsProjected` and
   `RegistrationTenantStoresReady=NoRegistrationNamespaces`.
2. **Latched errors**: the suite injects a terminal
   `Progressing=False/InvalidConfiguration` condition on the registration's
   Project child through the status subresource, because the pinned K-ORC
   retries transport errors itself. With a 409 message, `AccountReady` holds at
   `ServiceAccountsFailed` for 60 s and the Project keeps its condition. With a
   `connection refused` message, the operator clears the condition within
   180 s, the registration returns to `Ready=True` with
   `AccountReady=AccountProvisioned` within 300 s, and
   `status.account.projectID` is unchanged.
3. **Rotation**: a `CredentialRotation` with `reMint: true` rotates the account
   password. Within 300 s the consumer password changes,
   `status.account.passwordGeneration` reaches 2, `lastPasswordRotation` is set,
   `…-password-v2` appears and `…-password-v1` is pruned. The User child's
   `appliedPasswordRef` and its `cobaltcore.c5c3.io/password-generation`
   annotation follow. The verify Job then runs with the old password in hand and
   proves the new one authenticates while the old one is rejected.
4. **Collision** (decision D6): an admin Job seeds a `metering` catalog row and a
   `legacy` user, then `legacy` registers against both with no `adopt` and holds
   at `CatalogReady=False/ServiceCollision` and
   `AccountReady=False/ServiceAccountCollision`, each message naming the field
   that consents to a takeover. The waits gate on those reasons, since
   `ProbingForCollision` also reports `Ready=False` while the imports resolve.
   Nothing is taken over, re-checked after a 30 s settle. Patching
   `catalog.adopt: true` takes the row over at its seeded id, with no
   duplicate; the account half keeps holding; deleting the CR removes the adopted
   row from Keystone while the never-adopted user stays. The suite then applies
   `legacy` again, waits for the user collision (its message names
   `set account.adopt=true`), and patches `account.adopt: true`. Within 600 s
   `AccountReady` reports `AccountProvisioned` at the seeded user id, which the
   admin Job finds once in Keystone. `passwordGeneration` is 2,
   `lastPasswordRotation` is set, the User child's `appliedPasswordRef` ends in
   `password-v2` with generation annotation 2 and no
   `cobaltcore.c5c3.io/password-takeover` annotation, `…-password-v1` is pruned
   and no probe is left. The `legacy-verify` Job authenticates with the
   delivered password, which proves the takeover applied it. Deleting the CR
   then removes the catalog row and the adopted user from Keystone.
5. **Deletion**: deleting `workflow` leaves no K-ORC object under its labels, no
   consumer Secret, ExternalSecret, PushSecret, source Secret or password Secret,
   no key in OpenBao (data or metadata), and no service or user row in Keystone.
   The plane stays `Ready=True` with `NoServiceRegistrationsProjected`.

Its ControlPlane is its own: the webhook admits one per namespace, so the suite
runs a Keystone-only plane named `cp` in the ephemeral test namespace and seeds
the same two OpenBao prerequisites the sibling does (`write-bootstrap-secrets.sh`
with `KORC_CONTROLPLANES` pointing at its own identity, then
`setup-database-tenant.sh`). Before the first registration lands it waits for
`InfrastructureReady`, `DBCredentialsReady`, `KeystoneReady`, `KORCReady`,
`AdminCredentialReady`, `ESOTenantStoreReady` and `Ready`. The tenant-store wait
is the one addition over the sibling: the registration's
ExternalSecret and PushSecret ride the plane's own-namespace
`openbao-tenant-store`, so the store is proven up before a delivery that never
starts can be blamed on the registration.

Two Job fixtures do the looking. `workflow-verify` mounts the consumer Secret and
runs `openstack token issue` and `openstack catalog show`, templated over the
registration name, the catalog entry to show, and the endpoint URL that entry
must carry. The rotation leg additionally hands it the pre-rotation password
through a Secret it creates and deletes around the run, so the cleartext never
lands in the Job object.
`admin-osc-seed` and `admin-osc-show` mount the plane's `k-orc-clouds-yaml` and
drive the same CLI as the cloud admin, for the rows only an admin can see or
create. Both print a `SERVICE_ID=` and a `USER_ID=` line the test script parses
out of the Job log, with `ABSENT` for a row that is gone.

The teardown proves the order the ControlPlane's finalizer keeps for its
Keystone and leaves the Keystone to that finalizer. Before the plane is deleted the
suite requires a live value at the Keystone's fernet-keys backup path, so the
purge check that follows cannot pass on a path that was never written. Once the
plane is gone, the Keystone `cp-keystone` must be absent, the namespace must hold
no `OpenBaoCleanupStalled` or `KeystoneTeardownStalled` event, and neither
`openstack/keystone/{namespace}/cp-keystone/fernet-keys` nor
`.../credential-keys` may still be in OpenBao, live or soft-deleted. A teardown
that let the cascade reap the tenant store together with the Keystone would end
through one of those stall breakers and leave the keys in OpenBao.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it
fourth, after the full-chain, foreign-namespace and keystone-user suites. It is
the fourth chainsaw step of the `e2e-controlplane` CI job.

### keystone-user

Covers the order kinds: a `KeystoneUser` from a namespace the ControlPlane
assigns through `spec.namespaceAssignments`, the `KeystoneProject`,
`KeystoneRoleAssignment`, `KeystoneCatalogEntry` and
`KeystoneApplicationCredential` ordered beside it, and a `MariaDBDatabase`.
The user and the application credential arrive without a tenant store: the
operator writes each Secret beside its order itself and backs it up through the
ControlPlane namespace's own store. The application credential is created by
K-ORC authenticated as the ordered user, not as the admin. The database order's
OpenBao role is written by the operator through its own OpenBao login, and its
credential is issued by the database engine. Unit tests and envtest see neither
Keystone nor OpenBao nor ESO, so this suite is where the three meet.

The plane is a Keystone-only `cp` in the ephemeral namespace that assigns one
namespace, `<namespace>-tenant`, and nothing else; it carries no
`allowedNamespaces`, and its entry starts without roles and without
`allowCatalogEntries`. The suite seeds the plane's two OpenBao prerequisites
itself, as the foreign-namespace suite does, and runs eleven steps:

1. **Delivery**: the order `workflow` reaches `Ready=True` with
   `UserReady=True/UserProvisioned` and `DeliveryReady=True/Delivered`,
   `status.secretName` reads `workflow-credentials` and `status.secretKeys`
   both keys, and one labelled K-ORC User sits in the plane's namespace. The
   fixture keeps the default schedule, so `status.lastPasswordRotation` and
   `status.nextPasswordRotation` are set. The
   owner's namespace holds no secret store, certificate, PushSecret or
   ExternalSecret and no ServiceAccount besides `default`, the delivered Secret
   is the only labelled Secret there and is owned by the order, and its
   `clouds.yaml` carries no project. A Job in that namespace issues a token with
   it, and the OpenBao path read off the PushSecret holds a live value.
2. **Repair**: a `password` patched to `Zm9v` carries the generation's password
   again within 120 s, a deleted Secret is back within 120 s with an owner
   reference to the order, and the Job authenticates again.
3. **Rotation**: `spec.passwordGeneration: 2` reaches
   `status.passwordGeneration: 2`, the Secret carries the new password, the
   OpenBao path read off the PushSecret holds it too, the generation-1 password
   Secret is gone from the plane's namespace, and the Job authenticates with the
   new password. Then `spec.rotation.interval: 1m` rotates on the schedule to
   `status.passwordGeneration: 3` within 300 s, and `interval: 0s` turns the
   schedule off at once and clears `status.nextPasswordRotation`. The Secret
   carries a password other than generation 2's, OpenBao holds it, the
   generation-2 password Secret is gone, and the Job authenticates again.
4. **Pieces refused**: `workflow-project`, `workflow-member` and `workflow-dns`
   are applied. Within 5 min the project reads `Ready=True` with a
   `status.projectID`, the assignment reads `RoleNotAllowed` with a message
   naming `["member"]` and `admits roles []`, the catalog entry reads
   `CatalogNotAllowed` naming `allowCatalogEntries`, and no RoleAssignment,
   Service or Endpoint carries their labels. `workflow-appcred` reads
   `CredentialReady=False/NoRoleOnProject` and no K-ORC ApplicationCredential
   carries its labels; it is deleted again, because the duplicate assignment
   of step 5 would hold on it and step 6 times the schedule from its own
   creation.
5. **Pieces**: a JSON patch sets entry 0 to
   `{namespace, allowedRoles: [member], allowCatalogEntries: true}`. Within
   10 min both orders read `Ready=True`, the assignment carries its three ids
   and the entry its service id and two endpoint ids, one RoleAssignment, one
   Service and two Endpoints carry the labels, and a Job scoped through
   `OS_PROJECT_NAME` and `OS_PROJECT_DOMAIN_NAME` issues a token and prints the
   entry's public URL. `workflow-member-dup` reads `DuplicateRoleAssignment`
   naming `workflow-member` and projects nothing, `workflow-dns-dup` reads
   `ServiceCollision` and registers no Service, and both are deleted.
6. **Application credential**: `workflow-appcred`, on a 3m interval with a 2m
   grace period, reads `Ready=True` within 15 min with
   `CredentialReady=True/CredentialMinted`, generation 1, a credential id, a
   next rotation and an expiry. One labelled K-ORC ApplicationCredential and one
   `mint-cloud` Secret sit in the plane's namespace, the delivered Secret
   carries the three keys and a `v3applicationcredential` `clouds.yaml`, a Job
   authenticates with it, and the OpenBao path holds a live value. Within
   5 min the schedule reaches generation 2 with a new id, the old one in
   `status.previousCredentialID` and two labelled credentials, and the schedule
   goes off (`interval: 0s`). A Job authenticates with the superseded
   credential inside the grace period, the Secret names the new id,
   `status.nextRotation` is absent, and within 5 min the old credential is
   gone. A Job authenticates with the new credential, and a Job on a copy of
   the generation-1 document fails with Keystone's
   `Could not find Application Credential`. Raising `credentialGeneration` to 3
   creates a credential with a new id and no expiry, and a Job authenticates
   with it.
7. **Database**: `workflow-db` with `deletionPolicy: Retain` reads
   `Ready=True` within 10 min with `DatabaseReady=True/DatabaseProvisioned` and
   `DeliveryReady=True/Delivered`, `status.databaseName` `workflow_db`, the five
   keys in `status.secretKeys`, a `status.roleName` matching
   `^order\.<namespace>\.workflow-db-[0-9a-f]{8}-database$`, and the host
   `openstack-db.<namespace>.svc` on port 3306. One labelled Database CR with
   `spec.name` `workflow_db` and `cleanupPolicy` `Skip`, one labelled
   VaultDynamicSecret and one labelled ExternalSecret sit in the plane's
   namespace beside `order-db-creds` and `order-db-openbao-client`, and
   `bao read` on the role reports `db_name` `keystone-<namespace>`. A token of
   `order-db-creds` logged in as `order-db` reads the order's creds path and is
   denied with `permission denied` on `order.<namespace>-b.probe` and
   `order.kube-system.probe`; the operator's ServiceAccount logged in as
   `c5c3-operator` reads the order role and is denied on
   `database/mariadb/config/keystone-<namespace>` and on the built-in role
   `keystone-<namespace>`. Both tokens are revoked afterwards. The owner's
   namespace holds no store, certificate or ESO object and no ServiceAccount
   besides `default`, and the delivered Secret is owned by the order and
   carries a `v-` username. A Job there creates a table in `workflow_db`,
   writes and reads a row, and cannot reach the `keystone` schema. A patched
   and a deleted Secret come back within 120 s, and a `force-sync` annotation on
   the ExternalSecret delivers a new username within 5 min, moves
   `status.credentialsRefreshedAt`, and the Job succeeds again.
8. **Pieces freeze**: `allowedRoles: []` flips the assignment to
   `RoleNotAllowed` while its RoleAssignment stays and the scoped Job still
   authenticates; `allowCatalogEntries: false` flips the entry to
   `CatalogNotAllowed` while its Service stays. Restoring the entry returns both
   to `Ready=True`.
9. **Refusal**: an order `outsider` in `<namespace>-outsider`, which no entry
   assigns, holds at `NamespaceNotAssigned` on both conditions with a message
   naming `spec.namespaceAssignments`, and nothing carrying its labels appears,
   re-checked after a settle.
10. **Freeze**: removing `namespaceAssignments` flips `workflow` to
    `NamespaceNotAssigned` on both conditions, and the four pieces and
    `workflow-db` to it too, while the Secrets, the K-ORC User, the pieces'
    K-ORC children, the database order's Database CR, ESO objects and OpenBao
    role stay, and passwords patched to `Zm9v` in the user's and the database's
    Secrets still read `Zm9v` 90 s later. Restoring the full entry, roles and
    flag included, returns all six orders to `Ready=True`, the credential order
    at the generation and id it had and the database Secret with its current
    password.
11. **Teardown**: `workflow-db` goes first, after a login probe proves its last
    credential: its Database CR, VaultDynamicSecret, ExternalSecret and Secret
    are gone, `bao read` on its role fails, the last credential no longer
    authenticates, and a root login still lists `workflow_db`. A re-order with
    `deletionPolicy: Delete` reaches `Ready=True` with `cleanupPolicy` `Delete`
    on its Database CR, and deleting it drops `workflow_db`. Deleting
    `workflow-member` then holds it at
    `ReferencedByApplicationCredentials` naming `workflow-appcred`, with its
    RoleAssignment in place, and deleting `workflow` then holds it at
    `ReferencedByRoleAssignments` naming `workflow-member`, with its K-ORC User
    in place. Deleting `workflow-appcred` removes its credentials, `mint-cloud`
    document, source Secret, PushSecret and delivered Secret, and its key is
    gone from OpenBao, data and metadata. `workflow-member` then goes with its
    RoleAssignment and Role import, and `workflow` follows: the Secret is gone,
    nothing carrying the user's labels is left in the plane's namespace, and its
    key is gone from OpenBao, data and metadata. Deleting `workflow-dns` and
    `workflow-project` removes their Services, Endpoints, Region import and
    Project. The plane is then deleted in the order the foreign-namespace suite
    checks.

The target-cluster path is driven by
[orders-target-cluster](#orders-target-cluster), in a job of its own, and the
two-API-server envtest `TestIntegration_Multicluster_ControlPlanePlacement`
proves its placement rules without a Keystone.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it third.
It is the third chainsaw step of the `e2e-controlplane` CI job, reporting as
`chainsaw-report-keystone-user`.

### healthcheck

Asserts the wait direction of the readiness chain from the Keystone API to the
`ControlPlane`. The c5c3-operator mirrors the Keystone child's `Ready` into
`KeystoneReady` through `ProjectChild`, and the child's `Ready` requires
`KeystoneAPIReady`, which the keystone-operator sets from its own `/v3` probe.
The suite brings up the Keystone-only plane `cp` in chainsaw's ephemeral
namespace with the presence guard, seeding and waits of
[keystone-service](#keystone-service), and asserts that:

- a watcher started before the apply, sampling the plane and then its child
  every 2 s, sees the plane at `KeystoneReady=False/WaitingForKeystone` and
  never at `KeystoneReady=True` before the child's `KeystoneAPIReady` first
  reads `True`, and never sees `Ready=True` while `KeystoneReady` is not
  `True`. A sample whose read of the child failed is skipped;
- when the `Ready` wait first succeeds, a single `GET` of
  `http://cp-keystone.<namespace>.svc:5000/v3` from a pod on the keystone image
  answers 200, with no retry;
- the snapshots of both objects taken at that moment carry
  `KeystoneReady=True/KeystoneReady` and `Ready=True/AllReady` on the plane and
  `KeystoneAPIReady=True/APIHealthy` and `Ready=True/AllReady` on the child;
- their `lastTransitionTime` values order child `KeystoneAPIReady`, child
  `Ready`, plane `KeystoneReady`, plane `Ready`. Both operators write them from
  the clock of the same kind node, and equal values pass.

The drop direction, a `Ready` plane whose API stops answering, is out of
scope: the keystone-operator caches a healthy probe for 30 s and re-probes
when it expires, so a timed outage check would race that cache. The checks on
the child's `KeystoneAPIReady` stop at its first `True` sample for the same
scope: after that, the plane follows a child drop only on its next reconcile.
Any failed check prints the watcher's whole transcript. The OpenBao root token
is staged in `openbao-0` under `/tmp/.bao-token-<namespace>` and removed in
`finally`. The staging fails when the file's size differs from the token's
length.
The suite pins `catch` at 5m and `finally` at 15m, for a ceiling of
30+5+15+15 = 65 minutes.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it fifth.
It is the fifth chainsaw step of the `e2e-controlplane` CI job, reporting as
`chainsaw-report-controlplane-healthcheck`.

### pod-security-restricted

Asserts that a managed `ControlPlane` reconciles under the restricted
[Pod Security](https://kubernetes.io/docs/concepts/security/pod-security-standards/#restricted)
profile. Directly after the presence guard, the script labels chainsaw's
ephemeral namespace `pod-security.kubernetes.io/enforce=restricted` and
`pod-security.kubernetes.io/enforce-version=latest` and reads both labels back.
It then brings up the same Keystone-only plane as [healthcheck](#healthcheck)
and asserts that:

- the plane reaches `Ready=True` with reason `AllReady`;
- `mariadb/openstack-db` carries the pod context's `runAsUser` 999 and seccomp
  profile `RuntimeDefault`, and the container context's
  `allowPrivilegeEscalation` false and `capabilities.drop` `[ALL]`;
- `memcached/openstack-memcached` carries `spec.security.podSecurityContext`
  with `runAsUser` 11211 and seccomp profile `RuntimeDefault`, and
  `spec.security.containerSecurityContext` with `allowPrivilegeEscalation`
  false. These are the contexts the
  [reconciler projects](../c5c3/controlplane-reconciler.md#reconcileinfrastructure);
- the `metadata.generation` of neither CR moves over the next 60 s, so the
  backing operators and the c5c3-operator do not take turns rewriting the
  contexts it projected;
- pod `openstack-db-0` and the pods labelled
  `app.kubernetes.io/name=memcached,app.kubernetes.io/instance=openstack-memcached`
  are `Running`;
- no event in the namespace carries `violates PodSecurity "restricted:latest"`.

The suite does not require every pod to be `Running` or `Succeeded`: a
Keystone Job attempt that failed while MariaDB was still starting leaves a
`Failed` pod that restricted admitted. The Keystone child's own pods and Jobs
are proven under restricted by the
[Keystone pod-security-restricted suite](./keystone-e2e-tests.md#pod-security-restricted); this suite
adds the c5c3-owned backing services and the c5c3-projected Keystone spec. The
fixture's single-replica database keeps Galera out of the suite, and with it
the one init pod start a fresh Galera cluster has refused before its init
context is added. Labelling the ephemeral namespace keeps chainsaw's namespace
cleanup and the per-namespace seeding unchanged. The `catch` prints the
namespace labels and every violation event in full. The ceiling is the same
65 minutes as healthcheck's.

Run it locally against a full ControlPlane stack with
`E2E_REQUIRE_CONTROLPLANE_STACK=true make e2e-controlplane`, which runs it sixth.
It is the sixth chainsaw step of the `e2e-controlplane` CI job, reporting as
`chainsaw-report-controlplane-pod-security-restricted`.

### c5c3-operator-metrics

Asserts the c5c3-operator chart's ServiceMonitor on a live cluster. The suite
lives in `tests/e2e/c5c3-operator/metrics/`, runs in `c5c3-system` in the
`e2e-operator (c5c3)` job, and mirrors the service operators' metrics suites. It
installs a second release, `c5c3-operator-metrics`, with
`monitoring.serviceMonitor.enabled=true`, a 30s interval and the webhook off.
Every object that release renders is named after it, so nothing collides with
the primary `c5c3-operator` release. Its manager competes for the primary's
lease `c5c3.openstack.c5c3.io`, so it stays a leader-election standby that
reconciles nothing and still serves metrics. The suite asserts that:

- ServiceMonitor `c5c3-operator-metrics` carries the release's name, instance
  and `managed-by` labels, selects on name and instance, and names the endpoint
  `port: metrics`, `path: /metrics`, `interval: 30s`;
- the API server's proxy to that Service port returns a non-empty body with a
  `rest_client_requests_total{` line within 60 s; client-go registers that
  family in every manager, and the standby's lease calls feed it;
- after `helm uninstall` the ServiceMonitor is gone within 60 s.

The chart's `operator-library` dependency must be vendored first.
`hack/ci-deploy-operator.sh` does that in CI; locally run
`helm dependency build operators/c5c3/helm/c5c3-operator`. The operator's own
`c5c3_operator_*` families are read from the primary release by
[sizing-profile](#sizing-profile), the suite that drives a mapped
sub-reconciler error.

### orders-target-cluster

Covers the orders of a service owner whose namespace lives on a registered
target cluster. The seven order kinds are applied on the target, the
c5c3-operator on the management cluster creates each piece against the plane's
Keystone, MariaDB and message bus, and it writes each Secret beside its order on
the target with the addresses the plane publishes for other clusters. Jobs on
the target use every Secret. The suite lives in
`tests/e2e-orders-multicluster/orders/`, outside `tests/e2e/`, because it needs
a second cluster.

The plane `cp` sits in the ephemeral namespace on the management cluster: the
keystone-user plane with a managed bus `cp-rabbitmq`,
`services.keystone.publicEndpoint`, `publishedDatabaseEndpoint` and
`publishedMessagingEndpoint` set to the management node's `InternalIP` on the
pinned NodePorts 30050, 30051 and 30052, and one entry that assigns
`orders-tenant` on `cobaltcore-target` with `allowedRoles: [member]` and
`allowCatalogEntries: true`. The ports are pinned because the NodePort Services
copy Services only the plane creates, while the addresses have to be in the
plane from the start. Keystone is published over plain http, because the plane
carries no gateway. The target carries the access chart with
`assignedNamespaces={orders-tenant,orders-outsider}`, and its registration
Secret lists both under the `assignedNamespaces` key. The script reaches the
target through `kubectl --kubeconfig ../../../_output/cobaltcore-target.kubeconfig`.

The presence guard checks, in order: the target kubeconfig exists, the stack's
CRDs and pods are present as for keystone-user plus the RabbitMQ kinds, the
registration Secret lists both tenant namespaces under `assignedNamespaces`, and
the target serves the seven order CRDs and holds both namespaces. Each failure
names what is missing and SKIPs, or fails under
`E2E_REQUIRE_CONTROLPLANE_STACK=true`. The suite runs nine steps:

1. **Publish**: the plane reaches `InfrastructureReady`, `DBCredentialsReady`,
   `KeystoneReady`, `KORCReady`, `AdminCredentialReady`, `ESOTenantStoreReady`
   and `NamespaceAssignmentsReady`, its entry reads `Assigned`, and
   `kubectl expose service` creates `cp-keystone-public`,
   `openstack-db-public` and `cp-rabbitmq-public`, each patched to its pinned
   node port.
2. **Delivery**: `workflow` on the target reaches `Ready=True` with
   `UserProvisioned` and `Delivered`, its `workflow-credentials` beside it
   carries `auth_url: "http://<node InternalIP>:30050/v3"`, a read of that
   Secret on the management cluster answers `NotFound`, one K-ORC User and one
   PushSecret carry the order's labels in the plane's namespace, and a Job on
   the target issues a token.
3. **Pieces**: `workflow-project`, `workflow-member` and `workflow-dns` reach
   `Ready=True`, and a Job on the target scopes a token to the project and
   prints the entry's public URL.
4. **Application credential**: `workflow-appcred` reaches `Ready=True`, its
   Secret carries the three keys and the published `auth_url`, and a Job on the
   target authenticates with it.
5. **Database**: `workflow-db` reaches `Ready=True`, its Secret carries the node
   address as `host` and 30051 as `port`, and a Job on the target writes and
   reads a row and cannot reach the `keystone` schema. The Job connects with
   `check_hostname` off, because the server certificate does not carry the
   node's IP.
6. **Vhost**: `workflow-bus` reaches `Ready=True`, its Secret carries the node
   address and 30052, its `transport_url` names both, a Job on the target
   opens a kombu connection with it, and `rabbitmqctl authenticate_user` in
   `cp-rabbitmq-server-0` accepts the delivered user.
7. **Unassigned**: `unassigned` in `orders-outsider` holds at
   `NamespaceNotAssigned` on `UserReady` and `DeliveryReady` within 2 min, with a
   message naming `spec.namespaceAssignments` and `cobaltcore-target`; no K-ORC
   User and no Secret appear, re-checked after a settle.
8. **Unpublished**: with `publishedDatabaseEndpoint` cleared by a merge patch,
   `workflow-db2` reads `DeliveryReady=False/DatabaseNotPublished` within 2 min
   with a message naming the field, and no `workflow-db2-credentials` appears.
   Restoring the field takes it to `Ready=True` within 12 min: no ControlPlane
   watch reaches an order on a target cluster, so the edit arrives with the
   order's ten-minute refresh.
9. **Teardown**: `workflow-appcred` goes first. Deleting `workflow` then holds
   it at `ReferencedByRoleAssignments` naming `workflow-member`; the
   assignment, the catalog entry, the project, the user, both database orders
   and the vhost go after it. None of the five Secrets is left in
   `orders-tenant`, nothing labelled for an order of that namespace is left in
   the plane's namespace, and the plane goes down through its finalizer with
   K-ORC drained and the broker gone.

The script's budget is `exec: 45m`, with `catch` 5m, `finally` 15m and
`cleanup: 10m`, a ceiling of 75 minutes. Run it locally with
`make e2e-orders-multicluster` against the lean stack of the
`e2e-orders-multicluster` CI job, which reports it as
`chainsaw-orders-multicluster-report`.

## Scheduled Flux path run

`.github/workflows/flux-path.yaml` brings up the devstack of the
[ControlPlane quick start](../../quick-start-controlplane.md) against `main`
every night, the way the page tells a user to. It runs
`WITH_CONTROLPLANE=true make deploy-infra` on its default
`CONTROLPLANE_OPERATORS=flux` path, so the operators come from the charts and
images `main` published and K-ORC from its Flux source. Then
`hack/ci-quick-start-controlplane.sh up` runs Steps 3 to 6 of the page with the
page's full CR: Keystone, Horizon, Glance, Placement, Barbican, Neutron and Nova
over a referenced OVNCentral. The run fails when the ControlPlane
`controlplane` in `openstack` does not become `Ready`.

The `e2e-controlplane` job proves the same chain on operators built from the
checkout. Only this run installs what `main` published, so it is the one that
sees a chart that no longer installs, an operator digest that no longer
resolves, an expired K-ORC tag or a quick start CR the published operators
reject.

### Triggers and jobs

| Trigger | When |
| --- | --- |
| `schedule` | Every night at 02:45 UTC, after the 01:30 start and 75-minute wall of the [performance nightly](./reconcile-performance-benchmark.md) |
| `workflow_dispatch` | By hand, from the Actions tab or with `gh workflow run flux-path.yaml` |
| `pull_request` | A pull request from a branch of this repository that changes the workflow, `hack/ci-quick-start-controlplane.sh`, `hack/ci-report-red-run.sh` or `hack/install-test-deps.sh`, whose `KIND_VERSION` the job creates its cluster with. GitHub dispatches `workflow_dispatch` only for a workflow on the default branch, so this trigger lets such a change prove itself before it merges. A fork's pull request skips the job |

The concurrency group is `flux-path-<event>-<ref>`, so a night never shares a
group with a dispatch. GitHub replaces a pending run with the next one queued in
its group, and in a shared group a second dispatch would cancel a night that
waits behind the first. A newer push cancels the run of a pull request.

| Job | Runner | Wall | Permissions | Steps |
| --- | --- | --- | --- | --- |
| `controlplane` | `self-hosted` | 90 minutes | `contents: read` | Creates the kind cluster from `hack/kind-config.yaml`, runs `setup-e2e-infra` with `WITH_CONTROLPLANE: "true"` as its only env, then `up`. On failure it writes the summary below into the job summary and into the artifact `flux-path-summary`, kept for 14 days, and dumps diagnostics with `OPERATOR: c5c3`. Its last step deletes the cluster under `always()` |
| `report` | `ubuntu-latest` | 5 minutes | `contents: read`, `issues: write` | Runs after a scheduled `controlplane` that did not succeed. Downloads `flux-path-summary`, if the job uploaded it, and runs `hack/ci-report-red-run.sh` |

The quick start asks for 16 GB of memory for the container runtime alone, which
is why `controlplane` runs on a self-hosted runner. A green night is estimated
at 40 to 45 minutes. The job does not log in to GHCR: a user pulls the public
images anonymously, and the night does the same.

### Stages of `up`

`up` applies the page's `# controlplane-ovn.yaml` block and its first
`# controlplane.yaml` block, so an edit to either block changes what the next
night applies. `tests/unit/hack/ci_quick_start_controlplane.bats` runs `up`
against the page on every pull request with a stubbed `kubectl`, and a
structural edit fails it: a missing marker, or a CR of another kind, name or
namespace.

Before each stage `up` writes the stage's name to `_output/flux-path/stage`, and
after the last one it writes `done`. It stops at the first failure with exit 1.
A failing `kubectl apply` or `kubectl wait` prints
`ERROR: <stage>: kubectl <arguments> failed (exit <code>)` below kubectl's own
message.

| Stage | What it does | Timeout |
| --- | --- | --- |
| `extract` | Copies the two blocks to `_output/flux-path/`. Fails with `ERROR: <doc> has no yaml block that starts with '<marker>'` when a block is missing, and with `ERROR: <copy>: <field> is '<value>', expected '<expected>'` unless the copies are an `OVNCentral` and the `ControlPlane` `controlplane`, both in `openstack`. On port 443 it deletes every `publicEndpoint` from the CR copy, as the CR's comments say | None |
| `ovn` | Applies the OVNCentral and waits for `Ready` | 600 s (`OVN_TIMEOUT`) |
| `apply` | Applies the ControlPlane | None |
| `mariadb` | Waits for `mariadb/openstack-db` to exist with `kubectl wait --for=create`, then waits for `Ready` | 600 s for both (`MARIADB_TIMEOUT`) |
| `onboard` | Reads the root token from Secret `openbao-init-keys` in `shared-services` and runs `deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh openstack controlplane` with the token in `BAO_TOKEN`. Fails with `ERROR: cannot read Secret shared-services/openbao-init-keys` or `ERROR: Secret shared-services/openbao-init-keys carries no root_token` before the script runs | None |
| `ready` | Waits for the ControlPlane's `Ready` | 1800 s (`READY_TIMEOUT`) |

The `mariadb` stage waits for the MariaDB to exist first because the page's
`kubectl wait` fails with NotFound when it runs before the c5c3-operator has
created the MariaDB. A user typing it seconds after the apply never sees that,
and a script does. The `ready` timeout is twice the page's 15 minutes, because
a CI node cold-starts a service about four times slower than a workstation.
The token reaches the onboarding script through its environment only and
appears in no argument and no output.

When a step of `controlplane` fails,
`hack/ci-quick-start-controlplane.sh summary _output/flux-path/summary.md` writes
a Markdown report: the stage the run stopped in (`deploy-infra` when `up` never
started), the ControlPlane's conditions as a table, the OVNCentral's `Ready`
condition, `kubectl get helmrelease -A` and the Flux sources in `flux-system`. A
read that fails writes `(unavailable: <error>)` in its place. The report reads
no Secret, because it goes into a public issue.

### Tracking issue

A scheduled run whose `controlplane` job did not succeed files one tracking
issue titled `Scheduled Flux path run is red`. The `report` job runs
`hack/ci-report-red-run.sh`, which creates the issue on the first red night and
comments on it on every later one. It takes only an open issue that
`github-actions[bot]` opened: the repository is public, so anyone can open an
issue of that title, and the script ignores such an issue. The body names the
result (a night a person cancelled reports `cancelled`), links the run, names
the commit and carries the summary, cut at 60000 bytes because GitHub rejects a
body over 65536 characters. A night that hit its wall uploaded no summary, and
the body says to read the run log instead. The script reads every page of the
open issues and adds no label. A failed listing files nothing, so a transient
API error does not open a duplicate.

A maintainer closes the issue once the cause is fixed. A green night leaves it
open, because a lucky green would close an issue whose cause nobody fixed. A
dispatch or a pull request run never reports.

### Reproducing a night locally

```bash
WITH_CONTROLPLANE=true make deploy-infra
hack/ci-quick-start-controlplane.sh up
```

On macOS pass `KIND_HOST_PORT=8443` to both commands; `up` then keeps the CR's
`publicEndpoint` lines. Keep `CONTROLPLANE_NAME` at its default: deploy-infra
seeds the admin password for that name, and `up` fails in `extract` when the
page's CR carries another one. The header of the script lists its other
environment variables, among them `STATE_DIR` and the three timeouts.

## File Layout

```text
tests/e2e/c5c3/
├── admin-password-scoping/
│   ├── chainsaw-test.yaml              Per-CR admin-password projection
│   └── 00-controlplane-cr.yaml         ControlPlane CR (controlplane; ephemeral namespace)
├── db-credential-scoping/
│   ├── chainsaw-test.yaml              Per-CR DB-credential projection
│   └── 00-controlplane-cr.yaml         ControlPlane CR (controlplane; ephemeral namespace)
├── dedicated-backing-services/
│   ├── chainsaw-test.yaml              Per-service dedicated database/cache opt-in
│   └── 00-controlplane-cr.yaml         ControlPlane CR (cp; ephemeral namespace)
├── dedicated-namespaces/
│   ├── chainsaw-test.yaml              Per-service dedicated namespaces + lifecycles
│   ├── 00-controlplane-cr.yaml         ControlPlane CR (cp; @KEYSTONE_NS@/@HORIZON_NS@ tokens)
│   └── 01-keystoneservice-nova.yaml    The parked registration in the Managed Keystone namespace (@KEYSTONE_NS@/@CP_NS@ tokens)
├── deletion-orchestration/
│   ├── chainsaw-test.yaml              ORC-teardown finalizer sequencing
│   └── 00-controlplane-cr.yaml         ControlPlane CR (deletion-orch; ephemeral namespace)
├── env-key-material/
│   └── chainsaw-test.yaml              c5c3-operator pod spec and process environment free of key material
├── external-keystone/
│   ├── chainsaw-test.yaml              External mode vs an operator-free Keystone
│   ├── 00-fixture-keystone.yaml        Kolla-shaped MariaDB, Memcached and Keystone (no operator)
│   ├── 01-fixture-catalog-setup-job.yaml  Non-default identities, duplicate service, second region with an unreachable internal row
│   ├── 01-fixture-seed-job.yaml        Identity data of the brownfield Kolla suite's seed
│   ├── 02-admin-password-secret.yaml   Fixture admin password for the main CR
│   ├── 02-controlplane-external.yaml   Main External CR
│   ├── 03-controlplane-wrong-password.yaml  Wrong-password negative case
│   ├── 04-controlplane-stalled.yaml    Unreachable internal endpoint of RegionTwo
│   ├── 05-controlplane-ambiguous.yaml  Ambiguous-catalog negative case
│   ├── 06-openstack-verify-job.yaml    openstack CLI verify Job
│   ├── 07-keystoneservice-nova.yaml    The brownfield registration (nova; compute + account)
│   ├── 08-nova-verify-job.yaml         openstack CLI verify Job on nova-credentials
│   └── 09-controlplane-preflight-base.yaml  Managed-mode CR for the preflight's dry run (never created)
├── full-controlplane-keystone/
│   ├── chainsaw-test.yaml              Full chain, link by link
│   ├── 00-controlplane-cr.yaml         ControlPlane CR (controlplane-keystone)
│   ├── 01-openstack-verify-job.yaml    openstack CLI verify Job
│   ├── 02-horizon-secret-key-externalsecret.yaml  Per-CP Horizon secret key
│   ├── 03-ovncentral-cr.yaml           Standalone OVNCentral the ControlPlane references
│   ├── 04-ovnchassis-cr.yaml           OVNChassis on the labelled node, which binds the server's port
│   ├── 05-neutronmetadataagent-cr.yaml Metadata agent on that chassis, gated on the generated secret
│   ├── 06-fake-compute.yaml            nova-compute built out of the published compute contract
│   ├── 07-hypervisor-operator-verify-job.yaml  Calls as the hypervisor operator's user
│   ├── 08-patch-upgrade.yaml           Link 8's merge patch (the target release)
│   ├── extraconfig-edit.sh             Link 7e, sourced by the step 1 script (inline, it passes the 128 KiB argument cap)
│   ├── secret-store-checks.sh          The verify Job's vault_index and OpenBao sizing checks, sourced for the same cap
│   └── horizon-login.sh                Link 2c's dashboard login and Link 8f's cache-session switch, sourced for the same cap
├── healthcheck/
│   ├── chainsaw-test.yaml              KeystoneReady and Ready wait for the Keystone API
│   └── 00-controlplane-cr.yaml         Keystone-only ControlPlane (cp; ephemeral namespace)
├── invalid-cr/
│   ├── chainsaw-test.yaml              ControlPlane admission rejections
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected ControlPlane CR per rule
├── invalid-keystoneservice-cr/
│   ├── chainsaw-test.yaml              KeystoneService admission rejections
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected KeystoneService CR per rule
├── invalid-keystoneapplicationcredential-cr/
│   ├── chainsaw-test.yaml              KeystoneApplicationCredential admission rejections (no webhook)
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected KeystoneApplicationCredential per rule
├── invalid-mariadbdatabase-cr/
│   ├── chainsaw-test.yaml              MariaDBDatabase admission rejections (no webhook)
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected MariaDBDatabase per rule
├── invalid-keystonecatalogentry-cr/
│   ├── chainsaw-test.yaml              KeystoneCatalogEntry admission rejections (no webhook)
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected KeystoneCatalogEntry per rule
├── invalid-keystoneproject-cr/
│   ├── chainsaw-test.yaml              KeystoneProject admission rejections (no webhook)
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected KeystoneProject per rule
├── invalid-keystoneroleassignment-cr/
│   ├── chainsaw-test.yaml              KeystoneRoleAssignment admission rejections (no webhook)
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected KeystoneRoleAssignment per rule
├── invalid-keystoneuser-cr/
│   ├── chainsaw-test.yaml              KeystoneUser admission rejections (no webhook)
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected KeystoneUser per rule
├── invalid-rabbitmqvhost-cr/
│   ├── chainsaw-test.yaml              RabbitMQVhost admission rejections (no webhook)
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected RabbitMQVhost per rule
├── invalid-sizingprofile-cr/
│   ├── chainsaw-test.yaml              SizingProfile admission rejections
│   ├── _generate.py                    Canonical scaffold + generator for the fixtures
│   ├── test_generate.py                Generator unit tests (make verify-invalid-cr-fixtures)
│   └── NN-*.yaml                       One rejected SizingProfile per rule
├── keystone-service/
│   ├── chainsaw-test.yaml              Own-namespace registration, five legs
│   ├── 00-controlplane-cr.yaml         Keystone-only ControlPlane (cp; no allowlist)
│   ├── 01-keystoneservice-workflow.yaml  The round-trip registration (workflow)
│   ├── 02-keystoneservice-legacy.yaml  The colliding registration (legacy)
│   ├── 03-openstack-verify-job.yaml    openstack CLI verify Job on the consumer Secret
│   ├── 04-openstack-admin-job.yaml     openstack CLI admin Job (seed / show)
│   └── 05-credentialrotation-workflow.yaml  Rotation trigger for workflow
├── keystone-service-foreign-namespace/
│   ├── chainsaw-test.yaml              Cross-namespace registration, three legs
│   ├── 00-controlplane-cr.yaml         Keystone-only ControlPlane (cp; @TENANT_NS@ token)
│   ├── 01-keystoneservice-tenant.yaml  The admitted registration (workflow)
│   ├── 02-keystoneservice-outsider.yaml  The refused registration (outsider)
│   └── 03-openstack-verify-job.yaml    openstack CLI verify Job on the consumer Secret
├── keystone-user/
│   ├── chainsaw-test.yaml              Keystone and database orders, eleven steps
│   ├── 00-controlplane-cr.yaml         Keystone-only ControlPlane (cp; @TENANT_NS@ assigned)
│   ├── 01-keystoneuser-tenant.yaml     The assigned order (workflow)
│   ├── 02-keystoneuser-outsider.yaml   The refused order (outsider)
│   ├── 03-openstack-verify-job.yaml    openstack CLI token issue on the delivered Secret
│   ├── 04-keystoneproject-tenant.yaml  The project order (workflow-project)
│   ├── 05-keystoneroleassignment-tenant.yaml  The role order (workflow-member)
│   ├── 06-keystonecatalogentry-tenant.yaml  The catalog order (workflow-dns)
│   ├── 07-openstack-scoped-verify-job.yaml  Project-scoped token issue and catalog show
│   ├── 08-keystoneroleassignment-duplicate.yaml  The duplicate order (workflow-member-dup)
│   ├── 09-keystonecatalogentry-collision.yaml  The colliding order (workflow-dns-dup)
│   ├── 10-keystoneapplicationcredential-tenant.yaml  The credential order (workflow-appcred)
│   ├── 11-openstack-appcred-verify-job.yaml  Token issue on the delivered application credential
│   ├── 12-mariadbdatabase-tenant.yaml  The database order (workflow-db; @DELETION_POLICY@ token)
│   └── 13-mariadb-verify-job.yaml      pymysql row write and read on the delivered database Secret
├── messaging/
│   ├── chainsaw-test.yaml              Shared RabbitMQ bus: provisioned, owned, sized, ready, torn down; five vhost order legs
│   ├── 00-controlplane-cr.yaml         ControlPlane CR (cp; ephemeral namespace; @TENANT_NS@ assigned)
│   ├── 01-rabbitmqvhost-tenant.yaml    The vhost order (workflow; three-minute schedule)
│   └── 02-rabbitmqvhost-delete.yaml    The order whose vhost goes with it (workflow-delete)
├── multi-controlplane/
│   ├── chainsaw-test.yaml              Two-tenant isolation contract
│   ├── 00-tenant-a-controlplane.yaml   ControlPlane CR controlplane-a
│   ├── 01-tenant-b-controlplane.yaml   ControlPlane CR controlplane-b
│   └── 02-tenant-a-rotation.yaml       Rotation trigger for tenant-a only
├── pod-security-restricted/
│   ├── chainsaw-test.yaml              Managed ControlPlane under restricted:latest
│   └── 00-controlplane-cr.yaml         Keystone-only ControlPlane (cp; single-replica database)
├── secret-store-scoping/
│   └── chainsaw-test.yaml              Per-tenant OpenBao identity + isolation
└── sizing-profile/
    ├── chainsaw-test.yaml              SizingProfile resolution, edit and deletion
    └── 00-controlplane-cr.yaml         ControlPlane CR (cp; __PROFILE__ token)
```

The chart-level suite lives beside it:

```text
tests/e2e/c5c3-operator/
└── metrics/
    └── chainsaw-test.yaml              Second release's ServiceMonitor, its Service's exposition, uninstall
```

The two-cluster orders suite lives outside `tests/e2e/`:

```text
tests/e2e-orders-multicluster/
├── chainsaw-config.yaml                parallel 1, failFast, report chainsaw-orders-multicluster-report
└── orders/
    ├── chainsaw-test.yaml              Orders from a target-cluster namespace, nine steps
    ├── 00-controlplane-cr.yaml         ControlPlane with a bus and three published addresses (@PUBLIC_ENDPOINT@/@DB_ENDPOINT@/@BUS_ENDPOINT@)
    ├── 01-keystoneuser-target.yaml     The user order (workflow; @CP_NS@ token, as in every order)
    ├── 02-keystoneproject-target.yaml  The project order (workflow-project)
    ├── 03-keystoneroleassignment-target.yaml  The role order (workflow-member)
    ├── 04-keystonecatalogentry-target.yaml  The catalog order (workflow-dns)
    ├── 05-keystoneapplicationcredential-target.yaml  The credential order (workflow-appcred)
    ├── 06-mariadbdatabase-target.yaml  The database order (workflow-db)
    ├── 07-rabbitmqvhost-target.yaml    The vhost order (workflow-bus)
    ├── 08-keystoneuser-unassigned.yaml The refused order (unassigned, in orders-outsider)
    ├── 10-token-verify-job.yaml        openstack CLI token issue on the target
    ├── 11-scoped-token-verify-job.yaml Project-scoped token issue and catalog show on the target (@DOMAIN@ token)
    ├── 12-appcred-verify-job.yaml      Token issue with the application credential on the target
    ├── 13-mariadb-verify-job.yaml      pymysql row write and read at the published address, check_hostname off
    └── 14-bus-verify-job.yaml          kombu AMQP connection at the published address
```

## Related Resources

- [ControlPlane CRD API Reference](../c5c3/controlplane-crd.md) — CRD types, webhooks, validation rules
- [ControlPlane Reconciler](../c5c3/controlplane-reconciler.md) — Sub-reconciler contracts, finalizer, credential re-push
- [CI Workflow](../ci-cd/ci-workflow.md) — The dedicated `e2e-controlplane` and `e2e-orders-multicluster` jobs
- [Infrastructure E2E Deployment](../infrastructure/e2e-deployment.md) — `WITH_CONTROLPLANE` deployment wiring
- `tests/e2e/chainsaw-config.yaml` — Shared Chainsaw configuration
- `hack/ci-check-node-budget.sh` — The node budget gate of Link 6z

### federated-controlplane

`tests/e2e-controlplane-sso/` — the end-user SSO experience the ControlPlane
drives from its Keystone child's identity backends.

A **separate suite and a separate CI job** (`e2e-controlplane-sso`), not an
extension of `full-controlplane-keystone`: the identity-provider and directory
fixtures would otherwise lengthen that chain and couple its credential
assertions to federation, and — decisively — the ControlPlane webhook permits
one ControlPlane per namespace while `openstack-gw` sets
`allowedRoutes.namespaces.from: Same`. The two suites can share neither the
`openstack` namespace nor the Gateway, so each needs its own kind cluster.

It lives **outside `tests/e2e/`** (like `tests/e2e-operator-upgrade/`) because
it keeps declarative `assert` steps rather than the single guarded script step
`full-controlplane-keystone` uses. Chainsaw has no step-level skip, so a
presence guard cannot stop those asserts from running; moving the suite is what
keeps the per-CR `e2e-operator` job and `make e2e` from sweeping it up.

| Step | Behaviour Validated |
| --- | --- |
| 1. `controlplane-ready` | Keycloak, OpenLDAP, and the per-CP Horizon `SECRET_KEY` ExternalSecret come up; the ControlPlane reaches aggregate `Ready` |
| 2. `backends-ready` | Both `KeystoneIdentityBackend` CRs reach `Ready` and the Keystone child reports `IdentityBackendsReady=AllBackendsProjected` |
| 3. `projections` | Attaching the backends is the ONLY action taken, yet the Horizon child now carries the websso choices and multi-domain support, and the Keystone child the trusted origin and the `dev`-tagged sidecar image |
| 4. `rendered-settings` | The rendered `local_settings.py` carries `WEBSSO_ENABLED`, `WEBSSO_USE_HTTP_REFERER = False`, `SECURE_PROXY_SSL_HEADER`, and multi-domain support — but neither `OPENSTACK_KEYSTONE_DOMAIN_DROPDOWN` nor `OPENSTACK_KEYSTONE_DOMAIN_CHOICES`, which would bound the domain field to the domains the operator can enumerate |
| 5. `browser-sso-round-trip` | Waits for the Horizon **and** the Keystone child to observe their final spec and for both Deployments' rollouts to land, then one in-cluster browser, one cookie jar, three flows: (a) the login page offers the SSO choice and a free-text domain field; (b) the websso round trip completes through the gateway against the origin Keystone matches verbatim; (c) an LDAP-domain user logs in through that field |
| 6. `detach` | Deleting both backends clears `spec.websso` and `spec.multiDomain`; `trustedDashboards` survives, since it is derived from `services.horizon`, not from the backends |
| 7. `controlplane-multi-domain` | With no backend attached, a patched `services.horizon.multiDomain` dropdown over `Default` and `cobaltcore-local` reaches the Horizon child as written, with `defaultDomain: Default` resolved and no websso block, together with `services.horizon.session.backend: Cache`. Once both rollouts finish, the rendered `local_settings.py` carries `OPENSTACK_KEYSTONE_DOMAIN_DROPDOWN`, `OPENSTACK_KEYSTONE_DOMAIN_CHOICES`, the cache session engine and the sessions prefix `horizon-sessions-c434a8949d7f`, the login page offers the domain select, and `leela` of the SQL-backed domain `cobaltcore-local` gets a 32-character `sessionid` through it. Her session, loaded in a dashboard pod, holds `domain_token`, and no current dashboard pod logs `Using signed cookies as SESSION_ENGINE` |

**The browser runs in-cluster.** Unlike the gateway quick-start smokes (which
curl from the CI host through the kind `:443` → NodePort bridge), this suite
cannot: mid-flow the browser is redirected to Keycloak's issuer, the in-cluster
`keycloak.openstack` name the host cannot resolve. Exposing
Keycloak through the gateway instead would need a split-horizon DNS rewrite,
since `mod_auth_openidc` must reach the same issuer from inside the cluster.
The browser is therefore the Keystone pod (the image ships `python3`, no
`curl`), dialling the Envoy data-plane ClusterIP with the gateway hostname as
SNI and `Host`, so traffic traverses Envoy exactly as a real browser's would.

The ControlPlane CR pins `services.keystone.federationProxyImage.tag: dev` so
the suite exercises the `mod_auth_openidc` sidecar built by the pipeline, not
the `:latest` already published on `main`.

### e2e-autoscaling

`tests/e2e-autoscaling/` proves the API HorizontalPodAutoscalers and the opt-in
VerticalPodAutoscalers end to end on a full ControlPlane with metrics-server and
the kind VPA overlay (`WITH_VPA=true`). It runs as chainsaw Test
`c5c3-autoscaling` in its own CI job, `e2e-autoscaling`, on a kind cluster of
its own, and lives outside `tests/e2e/` for the reason
[federated-controlplane](#federated-controlplane) gives.

The ControlPlane `cp-autoscaling` carries the seven database-backed services of
`full-controlplane-keystone` (no Horizon) on the `Minimal` profile, with two
changes that make the caps testable and a third that makes the VPAs testable:

- `infrastructure.database.credentialsMode: Static`. The operators size each
  SQL user's `max_user_connections` from `autoscaling.maxReplicas`, but on the
  default `Dynamic` mode they create no MariaDB `User` CR and the OpenBao role
  sets no cap, so only a Static user carries one. Nothing seeds the Static KV
  paths, so the suite writes `kv-v2/openstack/<service>/openstack/cp-autoscaling/db`
  for each service (and `…/nova/…/api-db`) before it applies the plane.
- `spec.sizing`: Keystone runs two uWSGI processes and autoscales from one pod
  to three on `targetCPUUtilization: 150`, with a `scaleDown` behavior of a
  15 s window and a `Percent 100 / 15 s` policy. Glance, Placement, Barbican,
  Neutron, Cinder and Nova run `minReplicas = maxReplicas = 2`, which the HPA
  controller enforces before it reads any metric, so each is checked at its
  maximum without a load of its own.
- `verticalAutoscaling` on three components no HPA scales:
  `neutron.workers` (`InPlaceOrRecreate`, `maxAllowed.cpu: "1"`),
  `cinder.scheduler` (`Auto`, `minReplicas: 1`, `maxAllowed.cpu: "1"`) and
  `nova.conductor` (`Initial`, `minAllowed.memory: 256Mi`). The OVNCentral
  opts its Northbound and Southbound databases and northd in on its own spec,
  all with `"Off"`, so six blocks give seven VPAs: the Neutron block covers
  both worker Deployments.

| Step | Behaviour Validated |
| --- | --- |
| 1. `preflight` (3m) | metrics-server serves `/apis/metrics.k8s.io/v1beta1/nodes`, and the `controlplanes.c5c3.io` CRD exists |
| 2. `seed-and-apply` (5m) | The eight Static KV paths are seeded with a password generated inside the OpenBao pod, the suite's broker vhost and messaging Secret are created, and the OVNCentral and the ControlPlane are applied |
| 3. `controlplane-ready` (45m) | The ControlPlane reaches `Ready` |
| 4. `projection-and-shape` (5m) | The Keystone child and its HPA carry the `scaleDown` behavior; all seven HPAs target 150% CPU; Keystone runs one ready pod and every pinned API two; Keystone's PDB carries `maxUnavailable: 1`; the Placement child carries `spec.podDisruptionBudget.maxUnavailable: 1` from its sizing and its PDB `maxUnavailable: 1` without `minAvailable`, while the other five pinned PDBs carry `minAvailable: 1` without `maxUnavailable`; User `cp-autoscaling-keystone` carries `maxUserConnections: 22`, `(3+2)×2×(1+1)+2` |
| 5. `vertical-autoscaling` (15m) | The three sizing blocks reach the Neutron, Cinder and Nova children; each of the seven opted-in workloads has a VPA named like it, labelled with its CR, targeting its Deployment or StatefulSet, with the one `*` container policy (`RequestsOnly`, `cpu` and `memory`); the Cinder and Nova VPAs carry their update policy and bounds, and both Neutron worker VPAs `InPlaceOrRecreate`, and the two Raft VPAs the `minAllowed` floor of `70m` and `256Mi`; Keystone has no VPA and no workload has both a VPA and an HPA; `VPAReady` is `True/VPAReady` on the four opted-in children and `True/VPANotRequired` on the other four; the recommender provides a memory recommendation for the Northbound database's `ovsdb` container within 600 s and marks no VPA `ConfigUnsupported`; removing the Neutron block removes its two VPAs, turns its `VPAReady` to `VPANotRequired`, and leaves the other five |
| 6. `start-load` (7m) | Keystone is at one pod (HPA `desiredReplicas: 1`, one ready replica) within 240 s, whatever the plane's own traffic scaled it to after step 4, and only then the load Job is applied and its pod runs |
| 7. `scale-out` (8m) | The Keystone HPA reaches `desiredReplicas: 3` and the Deployment three ready pods; the peak `averageUtilization` seen is above 150. The step polls until it has seen both |
| 8. `keystone-at-maximum` (5m) | `check-connection-cap.sh` for Keystone at three pods, retried for up to 240 s while the load reaches the pods the HPA just added |
| 9. `service-burst` (8m) | The burst Job completes with six `RESULT` lines at `fail=0` |
| 10. `pinned-at-maximum` (10m) | `check-connection-cap.sh` for the six pinned APIs (Nova with its API and cell users), and the server-wide connection count stays below `@@max_connections` |
| 11. `load-result-and-scale-in` (20m) | The load Job completes with `fail=0` and at least 300 requests, and Keystone is back at one ready pod within 240 s, which the default 300 s window would not allow. Completed CronJob pods that match the Keystone scale target are removed while it polls (see below) |
| 12. `pdb-at-minimum` (8m) | Keystone's PDB allows one disruption, an Eviction of the remaining pod is admitted, and the Deployment and the Keystone child return to one ready pod and `Ready` |
| 13. `behavior-removal` (5m) | A JSON patch removes the Keystone behavior; the child carries none and the HPA's scale-down window reads 300 (or `spec.behavior` is absent) |

A test-level `catch` (5m) dumps the HPAs, the VPAs, `kubectl top pods`, pods,
events, both Jobs' logs and the live MariaDB connections per user. It also
prints the last 15 minutes of the seven API Deployments' logs, without
uWSGI's 2xx request lines and the two warnings Keystone writes for every token
it issues. Only those logs say why an API refused a request, and the cleanup
deletes their pods before the job's diagnostics dump, which keeps 30 lines
per pod.

The `cleanup` of step 2 (15m) runs when the test ends, whichever step it ends in,
and deletes both Jobs, the ControlPlane, the OVNCentral, the broker vhost and
the eight KV paths. The worst-case ceiling is the sum of these timeouts, 164 minutes.

**Completed CronJob pods.** The HPA reads every pod its scale target's
selector matches. The Keystone API Deployment selects on the
`app.kubernetes.io/name` and `app.kubernetes.io/instance` labels alone, and the
pods of the hourly trust-flush CronJob and of the key rotations carry both. A
Completed one reports no metrics, and on a scale-down the HPA counts a pod
without metrics at the full target, which holds Keystone one pod above its
minimum. Steps 4, 6 and 11 therefore delete the Succeeded Job pods of the
Keystone child while they poll (`keystone-hpa.sh drop-job-pods`), so the
scale-in they wait for depends on the behavior alone. Steps 8 and 10 do not
delete them: `check-connection-cap.sh` leaves every pod with a `job-name`
label out of its checks 3 and 4.

**Load and burst Jobs.** Both run the tempest image with the per-CR
`k-orc-clouds-yaml` Secret mounted, and exit 2 when its `admin` cloud is not a
`v3applicationcredential`. `02-keystone-loadgen-job.yaml` POSTs
`/v3/auth/tokens` from four threads for 900 s, each request on a fresh
connection, and counts only HTTP 201 as ok. `03-service-burst-job.yaml` issues
one token, reads the internal catalog endpoints, exits 2 with
`catalog has no internal <type> endpoint` when one is missing, and sends 60
GETs at a concurrency of 6 to each API. Only HTTP 200 counts: a 401 or 403 is
answered before the service reaches its database.

**`check-connection-cap.sh <child-cr> <sql-user>...`** exits 1 with a named
reason on the first failure:

1. exactly one HPA carries `app.kubernetes.io/instance=<child-cr>`;
2. its scale-target Deployment has as many ready replicas as the HPA maximum;
3. every pod of the Deployment has all containers ready (restart counts are
   printed);
4. every pod holds an ESTABLISHED TCP connection to port 3306, read from
   `/proc/net/tcp` and `/proc/net/tcp6` inside the pod;
5. each SQL user's `User` CR carries a positive `maxUserConnections`, MariaDB's
   `mysql.user.max_user_connections` equals it, and the user's
   `PROCESSLIST` count stays within it;
6. no pod of the child logged `max_user_connections` or `(1226,`, in its
   current or previous container.

**`mariadb-sql.sh <statement>`** runs one statement as root on
`openstack-db-0` and prints the rows without column names. It reads the root
password from the Secret the MariaDB CR's `spec.rootPasswordSecretKeyRef`
names and hands it to the client over stdin as `MYSQL_PWD`, so the password
is on no command line. `check-connection-cap.sh`, step 10 and the `catch` run
their SQL through it.

**`keystone-hpa.sh hpa|deploy|drop-job-pods`** prints the name of the Keystone
child's HPA or of its scale-target Deployment, or deletes the child's
Succeeded Job pods.

Run it locally against a cluster with the stack, K-ORC and the ten operators
deployed:

```bash
WITH_METRICS_SERVER=true WITH_VPA=true WITH_CONTROLPLANE=true \
  CONTROLPLANE_OPERATORS=external CONTROLPLANE_NAME=cp-autoscaling WITH_NFS=true \
  WITH_MESSAGING=true make deploy-infra
make e2e-autoscaling
```
