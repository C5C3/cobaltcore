---
title: Core Components
---

# Core Components

The components of the CobaltCore OpenStack stack, organized by layer. Each entry
links to the reference page that documents it in depth; the way the layers fit
together is described on the [Architecture](./index.md) page.

The figure shows where the components of the first five sections sit on the
management cluster.

![The management cluster: GitOps (flux-operator, FluxInstance) and Secrets & PKI (cert-manager, OpenBao, External Secrets Operator) next to the c5c3-operator, whose ControlPlane CR creates infrastructure CRs, service CRs, and K-ORC resources. The service operators for Keystone, Horizon, Glance, Placement, Barbican, Neutron, Cinder, and Nova manage those OpenStack services, which are exposed via the Gateway API. The OVN operator manages the OVN central and chassis layer. The infrastructure (MariaDB Galera, Memcached, opt-in RabbitMQ, Garage S3) is managed by its own operators. Optional target clusters, registered via kubeconfig Secrets, receive projected service workloads.](../diagrams/cobaltcore-management-cluster.svg)

## Orchestration

The **c5c3-operator** (`operators/c5c3/`) owns the top of the stack. It
reconciles a `ControlPlane` CR into infrastructure CRs, service CRs, and K-ORC
resources, and aggregates their readiness.

| CRD | API group | Description |
| --- | --- | --- |
| `ControlPlane` | `c5c3.io/v1alpha1` | Top-level resource for a whole control plane: infrastructure, services, identity plane ([CRD reference](../reference/c5c3/controlplane-crd.md)) |
| `CredentialRotation` | `c5c3.io/v1alpha1` | Rotates the admin application credential, or the service-account password of a KeystoneService, once on request ([reconciler reference](../reference/c5c3/controlplane-reconciler.md)) |
| `SizingProfile` | `c5c3.io/v1alpha1` | Cluster-scoped sizing a ControlPlane references between its built-in base profile and its own `spec.sizing`; it has no controller of its own ([CRD reference](../reference/c5c3/controlplane-crd.md#sizingprofile)) |
| `SecretAggregate` | `c5c3.io/v1alpha1` | Reserved for aggregating secrets into one consumer Secret; the kind ships its types only, with no controller yet ([CRD reference](../reference/c5c3/controlplane-crd.md#secretaggregate)) |
| `KeystoneService` | `c5c3.io/v1alpha1` | Registers one service against a ControlPlane's identity plane: catalog entry and service account, from the service's own namespace ([CRD reference](../reference/c5c3/keystoneservice-crd.md)) |
| `KeystoneUser` | `c5c3.io/v1alpha1` | Orders one Keystone user from a namespace a ControlPlane assigns, on the management cluster or a target cluster, and delivers its credentials as a Secret beside the order ([CRD reference](../reference/c5c3/keystoneuser-crd.md)) |
| `KeystoneProject` | `c5c3.io/v1alpha1` | Orders one Keystone project in the ControlPlane's admin domain from an assigned namespace ([CRD reference](../reference/c5c3/keystoneproject-crd.md)) |
| `KeystoneRoleAssignment` | `c5c3.io/v1alpha1` | Orders one role, on the namespace's role allowlist, for an ordered user on an ordered project ([CRD reference](../reference/c5c3/keystoneroleassignment-crd.md)) |
| `KeystoneCatalogEntry` | `c5c3.io/v1alpha1` | Orders one catalog entry, a service row and its endpoints, from an assigned namespace that admits catalog entries ([CRD reference](../reference/c5c3/keystonecatalogentry-crd.md)) |
| `KeystoneApplicationCredential` | `c5c3.io/v1alpha1` | Orders one application credential for an ordered user on an ordered project, rotates it on a schedule, and delivers it as a Secret beside the order ([CRD reference](../reference/c5c3/keystoneapplicationcredential-crd.md)) |
| `MariaDBDatabase` | `c5c3.io/v1alpha1` | Orders one database on the ControlPlane's shared MariaDB from an assigned namespace, with a user the OpenBao database engine issues and replaces every day, and delivers its credential as a Secret beside the order ([CRD reference](../reference/c5c3/mariadbdatabase-crd.md)) |
| `RabbitMQVhost` | `c5c3.io/v1alpha1` | Orders one vhost and a user on the ControlPlane's managed message bus from an assigned namespace, rotates the user on a schedule, and delivers the credentials as a Secret beside the order ([CRD reference](../reference/c5c3/rabbitmqvhost-crd.md)) |

## Service operators

One operator per OpenStack service (`operators/<service>/`), all built on the
scaffolding the Keystone operator establishes and all following the API-group
convention `<service>.openstack.c5c3.io`. The lifecycle, configuration and
readiness contracts they share, and where each controller departs from them,
are listed on [Operator Contracts](../reference/operator-contracts.md).

| Operator | CRDs | Service | Reference |
| --- | --- | --- | --- |
| keystone-operator | `Keystone`, `KeystoneIdentityBackend` | Identity | [Overview](../reference/keystone/) |
| glance-operator | `Glance`, `GlanceBackend` | Image | [Overview](../reference/glance/) |
| placement-operator | `Placement` | Resource tracking | [Overview](../reference/placement/) |
| horizon-operator | `Horizon` | Dashboard | [Overview](../reference/horizon/) |
| barbican-operator | `Barbican`, `BarbicanSecretStore` | Key management | [Overview](../reference/barbican/) |
| ovn-operator | `OVNCentral`, `OVNChassis` | SDN control plane and chassis | [Overview](../reference/ovn/) |
| neutron-operator | `Neutron`, `NeutronMetadataAgent` | Networking | [Overview](../reference/neutron/) |
| cinder-operator | `Cinder`, `CinderBackend`, `CinderBackupBackend` | Block storage | [Overview](../reference/cinder/) |
| nova-operator | `Nova`, `NovaCompute` | Compute control plane and compute pools | [Overview](../reference/nova/) |

The ovn-operator is the exception to the one-operator-per-service rule. It
manages no OpenStack service of its own; it owns the OVN and Open vSwitch
layer that the Neutron ML2/OVN driver programs.

## OpenStack resource management

**K-ORC**, the upstream
[OpenStack Resource Controller](https://k-orc.cloud/) (API group
`openstack.k-orc.cloud`), manages Keystone resources declaratively: domains,
projects, users, application credentials, regions, catalog services, and
endpoints. It is applied by a Flux `Kustomization` rather than a HelmRelease,
and the c5c3-operator drives its CRs for the admin application credential, the
service accounts, and the catalog. See
[K-ORC in the infrastructure manifests](../reference/infrastructure/infrastructure-manifests.md#k-orc-openstack-resource-controller).

## Infrastructure stack

The HelmReleases under `deploy/bases/operators/` install the backing services the
control plane depends on. Their configuration and the CRs built on top are
documented per component in
[Infrastructure Manifests](../reference/infrastructure/infrastructure-manifests.md):

- **cert-manager:** the base layer of the dependency graph; it issues webhook
  and endpoint TLS certificates
  ([section](../reference/infrastructure/infrastructure-manifests.md#cert-manager)).
- **mariadb-operator** with a Galera `MariaDB` CR as the shared database
  backend
  ([section](../reference/infrastructure/infrastructure-manifests.md#mariadb-galera-cluster)).
- **memcached-operator** with a `Memcached` CR for token and content caching
  ([section](../reference/infrastructure/infrastructure-manifests.md#memcached-cluster)).
- **rabbitmq-cluster-operator** serving the `RabbitmqCluster` CRD behind a
  ControlPlane's opt-in shared message bus
  ([section](../reference/infrastructure/infrastructure-manifests.md#rabbitmq-cluster-operator)).
- **garage-operator** with a `Garage` CR providing the S3 object store that
  backs Glance multi-store
  ([section](../reference/infrastructure/infrastructure-manifests.md#garage-object-store)).
- **openbao-operator** and the OpenBao proving instance, the secret store for
  the whole stack
  ([section](../reference/infrastructure/infrastructure-manifests.md#openbao-proving-instance),
  [bootstrap](../reference/infrastructure/openbao-bootstrap.md)).
- **External Secrets Operator (ESO)** syncing secrets between OpenBao and the
  cluster in both directions
  ([section](../reference/infrastructure/infrastructure-manifests.md#external-secrets-operator)).
- **prometheus-operator CRDs** so operators can ship `ServiceMonitor`
  resources without a full monitoring stack
  ([section](../reference/infrastructure/infrastructure-manifests.md#prometheus-operator-crds)).

## GitOps

The **flux-operator** manages FluxCD through a `FluxInstance` CR that syncs
`deploy/bases/operators/` from Git. HelmRelease ordering is expressed as
`dependsOn` edges with cert-manager at the base. See
[FluxInstance](../reference/infrastructure/infrastructure-manifests.md#fluxinstance)
and the
[dependency order](../reference/infrastructure/infrastructure-manifests.md#dependency-order).

## Observability and test infrastructure

Every operator exports Prometheus metrics
([Keystone Operator Metrics](../reference/keystone-operator-metrics.md) is the
reference set). The remaining pieces ship only with the kind overlay
(`deploy/overlays/kind/`) for development and CI:

- **kube-prometheus-stack** and **metrics-server** for local metrics, plus
  **Chaos Mesh**, which drives the
  [chaos e2e suites](../reference/testing/chaos-e2e-tests.md). These opt-in
  addons are documented in the
  [Kind Overlay Demo Addons section](../reference/infrastructure/infrastructure-manifests.md#kind-overlay-demo-addons).
- **dizzy**, the load/chaos stack around victoria-metrics, used by
  [dizzy chaos testing](../reference/testing/dizzy-chaos-testing.md).
- **frr-k8s**, the per-node FRR DaemonSet the BGP fabric suite peers from.
  A compute cluster that attaches to the fabric installs it with its own
  Flux; the [BGP Node Substrate](../reference/networking/bgp-node-substrate.md)
  describes it.
- **Envoy Gateway** as the demo Gateway API implementation
  (`deploy/overlays/kind/base/`); production overlays bring their own Gateway
  controller.
- The **Tempest image** (`images/tempest/`) executed by the
  [Tempest test infrastructure](../reference/testing/tempest-test-infrastructure.md).

## Planned components

Components from the original
[C5C3 architecture document](https://c5c3.github.io/C5C3/) without an
implementation in this repository are sketched under [Future](../future/):
the [Hypervisor Cluster](../future/hypervisor-cluster.md), the
[Storage Cluster](../future/storage-cluster.md), and a dedicated
[Management Cluster](../future/management-cluster.md). The not-yet-onboarded
OpenStack services are listed on the
[Architecture](./index.md#services-not-onboarded-yet) page.
