---
title: Infrastructure E2E Deployment
quadrant: infrastructure
---

# Infrastructure E2E Deployment

Reference documentation for the infrastructure E2E deployment automation.
The scripts deploy the infrastructure stack to a local kind cluster or, with
`EXTERNAL_CLUSTER=true`, to the cluster selected by the current kubeconfig
context. Chainsaw E2E tests validate the deployment.

## Architecture Overview

Four make targets drive the deployment:

| Target | What it does |
| --- | --- |
| `make install-test-deps` | Installs chainsaw, kind and kubectl, and flux under `WITH_FLUX_CLI=true` |
| `make deploy-infra` | Runs the 8-step deployment into kind or, with `EXTERNAL_CLUSTER=true`, the current kubeconfig cluster |
| `make e2e` | Runs the Chainsaw E2E tests against the cluster |
| `make teardown-infra` | Deletes the kind cluster or, with `EXTERNAL_CLUSTER=true`, removes the stack and keeps the cluster |

A plain `make deploy-infra` on kind brings up three groups of the figure:
GitOps, Secrets & PKI, and Infrastructure. The releases of all service
operators are suspended on kind (`deploy/overlays/kind/base/kustomization.yaml`).
`WITH_CONTROLPLANE=true` un-suspends them and deploys the c5c3-operator and
K-ORC, and the OpenStack services appear once a service CR or a `ControlPlane`
is applied.

![The management cluster: GitOps (flux-operator, FluxInstance) and Secrets & PKI (cert-manager, OpenBao, External Secrets Operator) next to the c5c3-operator, whose ControlPlane CR creates infrastructure CRs, service CRs, and K-ORC resources. The service operators for Keystone, Horizon, Glance, Placement, Barbican, Neutron, Cinder, and Nova manage those OpenStack services, which are exposed via the Gateway API. The OVN operator manages the OVN central and chassis layer. The infrastructure (MariaDB Galera, Memcached, opt-in RabbitMQ, Garage S3) is managed by its own operators. Optional target clusters, registered via kubeconfig Secrets, receive projected service workloads.](../../diagrams/cobaltcore-management-cluster.svg)

## Prerequisites

| Prerequisite | Details |
| --- | --- |
| Docker | Running Docker daemon (kind uses Docker containers as nodes) |
| kubectl | Kubernetes CLI for cluster interaction |
| kind | Kubernetes IN Docker for local cluster creation |
| flux | **Optional** — the Flux CLI is no longer required by `make deploy-infra`; bootstrap uses flux-operator + FluxInstance. Opt in with `WITH_FLUX_CLI=true make install-test-deps` for ad-hoc `flux logs` debugging. |
| chainsaw | Kyverno Chainsaw for E2E test execution |
| jq | JSON processor used by deployment scripts |

`make install-test-deps` installs chainsaw, kind and kubectl, and flux on request;
Docker and jq come from the package manager of the system.

## Makefile Targets

### `make deploy-infra`

Deploys the full infrastructure stack to a kind cluster by running
`hack/deploy-infra.sh`. The script executes an 8-step deployment sequence
(see [Deployment Sequence](#deployment-sequence) below). Exits 0 on success,
non-zero on any failure with a descriptive error message.
`EXTERNAL_CLUSTER=true make deploy-infra` deploys onto the cluster the current
kubeconfig context points at instead, with the
[`deploy/overlays/metal-stack/`](#lab-overlay-patches) overlay, and needs neither
Docker nor kind (see [`EXTERNAL_CLUSTER`](#environment-variables)).

### `make teardown-infra`

Deletes the kind cluster by running `hack/teardown-infra.sh`. Idempotent —
succeeds silently if no cluster exists. The kind teardown always exits 0.

`EXTERNAL_CLUSTER=true make teardown-infra` leaves the cluster in place and
removes the stack that `EXTERNAL_CLUSTER=true make deploy-infra` put on it. It
needs `kubectl` and [`yq`](https://github.com/mikefarah/yq) v4.40.1 or newer,
checks both before the first delete, and deletes in an order that lets every
finalizer run while its controller still exists.

Before the first delete the teardown unseals the shared OpenBao, the pod
`openbao-0` in `shared-services`, when it is sealed. OpenBao seals itself on
every restart of that pod, including an OOM kill. `make deploy-infra` unseals
it during bootstrap; the external-cluster teardown also unseals it before
deleting resources when needed. ESO finalizes the ControlPlane's backup
PushSecrets and tenant SecretStore through OpenBao. Step 1 deletes the
ControlPlane and the `eso-tenant-auth` ServiceAccount that the store uses to
log in. A sealed OpenBao can block those finalizers and make the wait in step 2
time out. The teardown sends the first threshold unseal keys of the Secret
`openbao-init-keys`, which `make deploy-infra` writes at init, on stdin, so no
key is an argument of `kubectl` or `bao`. Without the pod, and with an OpenBao
that is unsealed or was never initialized, it does nothing. A pod or seal
status it cannot read, a Secret it cannot read or that holds fewer keys than
the threshold, a key OpenBao rejects, and an OpenBao still sealed afterwards
each exit 1 before any delete, for instance with
`ERROR: cannot read the unseal keys in Secret shared-services/openbao-init-keys (the error is above).`

When the overlay has a `chaos-mesh/` kustomization (see
[Lab Chaos Mesh](infrastructure-manifests.md#lab-chaos-mesh)), Chaos Mesh goes
first, while `chaos-controller-manager`, `chaos-daemon` and the
helm-controller still run. The teardown reads the scope of the
`chaos-mesh.org` CRDs and deletes the schedules and workflows, which create
experiments, then every other namespaced kind of the group, then its
cluster-scoped kinds. The per-pod records `podnetworkchaos`, `podiochaos` and
`podhttpchaos` are left out: the controller writes them while it releases a
fault, they carry no finalizer, and step 8 removes them with their CRDs. An
experiment keeps its finalizer until the controller has released its fault,
so a delete that runs out exits 1 with kubectl's error and
`A Chaos Mesh experiment keeps its finalizer until chaos-controller-manager has released its fault. ...`,
which names the controller's log and warns that a finalizer removed by hand
leaves the fault injected. Then it deletes the render of `<overlay>/chaos-mesh`
without its Namespace: the HelmRepository, the HelmRelease, whose finalizer
has the helm-controller uninstall the chart, and the DaemonSet
`chaos-mesh-modules`. The Namespace holds Helm's release Secret, so step 7
deletes it. A CRD read that fails exits 1 with
`ERROR: cannot read the scope of the cluster's CRDs (kubectl's error is above).`
before any delete, and a render that fails exits 1 with
`ERROR: cannot render <overlay>/chaos-mesh (kustomize's error is above).`
before the overlay delete. The NetworkChaos modules the loader put on the
nodes stay until a node reboots.

When the overlay has a `dizzy-soak/` kustomization (see
[Lab dizzy soak](infrastructure-manifests.md#lab-dizzy-soak)), the dizzy soak
goes next, before the hypervisors: its servers would keep a `NovaCompute`
from being finalized. The teardown deletes the Job `dizzy-soak` and the pod
`dizzy-soak-reader` in `dizzy` in the foreground. The runner gets TERM, dizzy
removes the run's servers, volumes, ports and networks, and the runner writes
its report, within the pod's grace period of 540 seconds. Then the teardown
deletes the render of `<overlay>/dizzy-soak`: the K-ORC identity of the soak,
while K-ORC and Keystone still run, its ServiceAccount, ClusterRole and
ClusterRoleBinding, and the claim `dizzy-soak-reports` with the reports. A
delete that runs out exits 1 with kubectl's error before step 0, and a render
that fails exits 1 with
`ERROR: cannot render <overlay>/dizzy-soak (kustomize's error is above).`
before its delete. Then:

0. The lab hypervisors, when the overlay has a `hypervisor/` kustomization
   (see [Lab hypervisors](infrastructure-manifests.md#lab-hypervisors)), while
   the ControlPlane and every operator still run. Each kind is deleted only
   where its CRD exists:
   1. the servers, volume backups, volume snapshots and volumes of every
      project, while Nova and Cinder still answer. For every `ControlPlane`
      in `openstack` the teardown reads the Secret
      `<cp>-admin-password-cloud`, the admin `clouds.yaml` the c5c3-operator
      keeps current, and the image of the Deployment `<cp>-nova`, the
      ControlPlane's Nova API, then runs a pod `teardown-openstack-cleanup`
      in `openstack` from that image, which ships the openstacksdk, with the
      Secret under `/etc/openstack`, and execs a program into it that deletes
      the servers, then the backups, the snapshots and the volumes, each
      forced, an attachment left on a volume removed first, and polls each
      kind until none is left, within `TEARDOWN_TIMEOUT` for the whole run.
      Every line the program prints is logged, and the pod goes afterwards.
      A ControlPlane without the Secret, or without the Deployment because it
      runs no Nova, is logged and skipped. A read that fails exits 1 before
      anything is deleted; a pod that does not turn Ready in time exits 1
      and stays for a look; a run that ends 1 lists what is still present,
      and the teardown exits 1 once the pod is deleted;
   2. every `NovaCompute`, `NeutronMetadataAgent` and `OVNChassis` in
      `openstack`. A `NovaCompute` keeps its finalizer
      `nova.openstack.c5c3.io/compute-drain` until every one of its nodes is
      released: no server on it, its pod gone and its compute service deleted,
      so a pool that still holds a server sub-step 1 could not reach outlives
      the wait: the teardown exits 1 with the delete's error and the line
      `Delete the servers on the lab hypervisors first (openstack server list --all-projects).`;
   3. the `Hypervisor`, `Eviction` and `Migration` objects of `kvm.cloud.sap`,
      which Nodes own and garbage collection therefore never reaps;
   4. the fixtures, when the overlay has `hypervisor-fixtures/`. While the
      K-ORC domain `hvo-cc3test` exists, it is disabled first and the wait
      for K-ORC to apply that is bounded by `TEARDOWN_TIMEOUT`, because
      Keystone refuses to delete an enabled domain. The delete runs either
      way, so a rerun after a partial delete still removes the image and the
      flavor. A read of the domain that fails exits 1 before the delete:
      K-ORC applies no spec change to a domain that is being deleted, so one
      deleted while enabled could never be disabled;
   5. the hypervisor overlay, with the two operators, the libvirt DaemonSet
      and the migration port reservation;
   6. the `Deployment` and `PodDisruptionBudget` `maint-<node>` the hypervisor
      operator leaves in `kube-system`, for every node. Its lifecycle
      controller recreates them while it runs, so they go after sub-step 5;
   7. the labels `openstack.c5c3.io/chassis`,
      `openstack.c5c3.io/nova-compute-pool`,
      `nova.openstack.cloud.sap/virt-driver` and
      `cobaltcore.cloud.sap/node-hypervisor-lifecycle`, and the annotations
      `nova.openstack.cloud.sap/custom-traits` and
      `nova.openstack.cloud.sap/aggregates`, from every node.

   What the hypervisors left on the nodes, under `/var/lib/nova`,
   `/var/lib/libvirt` and `/etc/pki`, stays, and so do the reserved ports in
   `net.ipv4.ip_local_reserved_ports` until a node reboots.
1. When the `controlplanes.c5c3.io` CRD exists, the orders of the
   c5c3-operator first, in every namespace: every CR of the group `c5c3.io`
   whose `spec.controlPlaneRef` names a ControlPlane. Those are the eight
   order kinds the [Quick Start (Orders)](../../quick-start-orders.md) applies
   in `workflow`. Each keeps children in the ControlPlane's namespace, beside
   its Secrets, that only the stack can finalize:

   | Order kind | Children its teardown removes through the stack |
   |---|---|
   | `KeystoneUser` | K-ORC User, backup PushSecret |
   | `KeystoneProject` | K-ORC Project |
   | `KeystoneRoleAssignment` | K-ORC RoleAssignment and Role import |
   | `KeystoneApplicationCredential` | K-ORC ApplicationCredentials, backup PushSecret |
   | `KeystoneCatalogEntry` | K-ORC Endpoints, Service and Region import |
   | `KeystoneService` of a foreign service | K-ORC User, Project, Role, RoleAssignment, Service, Region and Endpoints |
   | `MariaDBDatabase` | OpenBao database role, ExternalSecret, VaultDynamicSecret, mariadb-operator Database |
   | `RabbitMQVhost` | backup PushSecret, topology operator Permissions, Users and Vhost |

   The teardown reads every namespaced `c5c3.io` kind but `ControlPlane`, so
   an order kind added later is covered without a change. Each order is
   logged as `Order: <namespace>/<kind>.c5c3.io/<name>`, and one delete per
   namespace, bounded by `TEARDOWN_TIMEOUT`, removes them. The holds of a
   user, a project and an assignment wait for the orders that use them. None
   of the children carries an owner reference to the ControlPlane, so its
   finalizer leaves them. Deleted after the ControlPlane, they could no longer
   be finalized: Keystone and the `eso-tenant-auth` ServiceAccount are gone,
   ESO keeps the SecretStore `openbao-tenant-store` while a PushSecret with
   `deletionPolicy: Delete` names it, the wait of step 2 runs out on that
   store, and step 2 takes MariaDB, OpenBao and the message bus. A CR the
   ControlPlane owns or labels with `c5c3.io/controlplane-name`, such as the
   `KeystoneService` of a service it runs, is its child and is left to its
   finalizer. A `CredentialRotation` and a `SecretAggregate` name no
   ControlPlane, carry no finalizer and go with their CRDs in step 8. A read of
   the CRDs or of the orders that fails exits 1 before any delete. Then every
   `ControlPlane` in `openstack`, so the c5c3-operator reaps its children.
   Then every `OVNCentral` in
   `openstack`, when the `ovncentrals.ovn.openstack.c5c3.io` CRD exists: the
   The ControlPlane references the quick start's `controlplane-ovn` without
   owning it. The object has no finalizer, and its database pods would
   otherwise hold their PVCs through step 4.
2. The infrastructure overlay (`kubectl delete -k <overlay>/infrastructure`)
   and the opt-in `deploy/overlays/kind/messaging` overlay, while their operators run.
   The proving `OpenBaoCluster` `openbao-instance` is switched to
   `deletionPolicy: DeletePVCs` first. Under the default `Retain` the
   openbao-operator strips the owner references of the instance's unseal-key
   and root-token Secrets before it clears its finalizer, and it is allowed
   neither: its admission policy denies the patch on the ESO-created
   unseal key, and the tenant RBAC grants no read on the root token. The step
   ends with a wait, bounded by `TEARDOWN_TIMEOUT`, until no CR of the stack's
   namespaced CRDs in `openstack` is still being reaped, that is, carries a
   deletion timestamp or has lost an owner of a stack kind. The ControlPlane
   delete of step 1 returns when the ControlPlane is gone. Its finalizer
   deletes the co-located Keystone and waits for it first, so the Keystone and
   the backup PushSecrets its OpenBao finalizer purges are finalized by then.
   Garbage collection reaps the other children afterwards (the SecretStore, the
   dedicated Barbican OpenBao instance), and the Keystone too when the
   finalizer gave up on it at its deadline; their finalizers need the operators
   step 3 uninstalls. Without the wait a slow finalizer loses its controller
   and holds the namespace in `Terminating`. The base overlay's Gateway and
   the objects the deploy applies outside the overlays are nobody's children
   and are left to steps 3 and 7. One `kubectl get` reads every kind per pass,
   A failed read keeps the wait open instead of treating the namespace as empty.

   When the overlay has an `nfs/` kustomization (see
   [Lab NFS stack](infrastructure-manifests.md#lab-nfs-stack)), step 2 ends
   with the NFS stack, while the helm-controller still runs to uninstall its
   chart. While the HelmRelease `kube-system/csi-driver-nfs` exists, it first
   waits, bounded by `TEARDOWN_TIMEOUT`, until no pod in any namespace mounts
   an inline `nfs.csi.k8s.io` volume and no PersistentVolume of that driver is
   `Bound`. The kubelet unmounts such a volume through the
   `csi-nfs-node` pod, and a pod that garbage collection terminates after that
   pod is gone stays in `Terminating` with its mount on the node and holds its
   namespace through step 7. A pod that mounts a share through a claim, as the
   `nfs-health` probe does, is found by the PersistentVolume its claim binds;
   the teardown never deletes that namespace. A read of the pods or the
   PersistentVolumes that fails, or that `yq` cannot parse, counts as pods
   left. Without the release the stack runs no NFS CSI driver, so there is no
   wait, and the pods and claims of a driver the platform runs are left alone;
   a read of the release that fails exits 1. A wait that runs out exits 1 with
   `ERROR: pods or bound PersistentVolumes still use an nfs.csi.k8s.io volume after <n>s:`
   and one `<namespace>/<name>` line per pod and one
   `pv/<name> (claim <namespace>/<name>)` line per PersistentVolume, before
   anything of the stack is deleted. Then it deletes `<overlay>/nfs`: the
   HelmRelease `csi-driver-nfs` in `kube-system`, whose finalizer has the
   helm-controller uninstall the chart, the NFS server with its Service and
   claim, and the DaemonSet `nfs-client-modules`. The NetworkPolicy
   `nfs-server-clients` of `<overlay>/nfs/client-policy.yaml` follows the
   server it guarded, when the overlay ships that file. Last comes the
   `CSIDriver` with the labels
   `helm.toolkit.fluxcd.io/name=csi-driver-nfs` and
   `helm.toolkit.fluxcd.io/namespace=kube-system`, which the helm-controller
   sets on every object of that release, so a `CSIDriver` the platform ships
   is never named; once the uninstall has finished, the delete finds nothing.
   The kernel modules the stack's pods loaded stay on the nodes until they
   reboot.

   When the overlay has a `ceph/cluster/` kustomization (see
   [Lab Ceph](infrastructure-manifests.md#lab-ceph)), step 2 then removes the
   lab Ceph with `teardown_ceph`, while the Rook operator and the
   helm-controller still run. It renders `ceph/cluster/`. While the CRD
   `cephclusters.ceph.rook.io` exists and the CephCluster `rook-ceph`
   answers, it reads the nodes the Ceph daemons run on, sets
   `spec.cleanupPolicy.confirmation` to `yes-really-destroy-data` and marks
   the CephCluster for deletion without waiting. Rook's pool and client
   controllers count a CephCluster marked for deletion under that policy as
   gone and release their CRs without a Ceph command. Then it deletes the
   render without its CephCluster: the CephClients, the CephBlockPools, the
   toolbox, the PushSecrets and the ExternalSecrets with their SecretStores,
   Certificates and ServiceAccounts, and waits for the CephCluster, which
   Rook deletes once no other Rook CR references it. A delete that runs out
   exits 1 with
   `The rook-ceph-operator has to clear the CephCluster's finalizer; ...`.
   Rook starts the cleanup Jobs `cluster-cleanup-job-<node>`, labelled
   `rook-ceph-cleanup=true`, only after the CephCluster is gone, so the
   teardown waits, bounded by `TEARDOWN_TIMEOUT`, until one Job per node of
   that read has finished, and logs each as `<name>: succeeded: <n>`. A wait
   that runs out exits 1 with
   `ERROR: the Rook cleanup Jobs in rook-ceph are not done after <n>s:` and
   the Jobs still running, or the number created. The number of nodes is
   saved on the namespace `rook-ceph` as the annotation
   `teardown.c5c3.io/ceph-nodes` before the CephCluster is marked, so a rerun
   that finds the CRD without the CephCluster waits for as many Jobs; without
   the annotation it waits for the cleanup Jobs that exist. A wait that
   passes removes the annotation, and a rerun that reads a value other than
   a decimal count exits 1 before the wait. Then it
   deletes the PVCs in `rook-ceph` and the render of `ceph/` without its
   Namespace, whose HelmRelease finalizer has the helm-controller uninstall
   the chart. A render that fails exits 1 before the deletes it feeds. The
   PushSecrets leave the keys in OpenBao, which go with OpenBao's volumes in
   step 4.
3. The base overlay without its Namespaces and FluxInstance. Every suspended
   HelmRelease with a release history and every suspended Flux Kustomization
   with an inventory is resumed first, because Flux neither uninstalls a
   suspended release nor prunes a suspended Kustomization. The Gateway and
   GatewayClass go first, while Envoy Gateway clears their finalizer, and the
   opt-in `kube-prometheus-stack` goes after the rest, in three deletes: its
   HelmRelease, by the file `deploy/bases/prometheus/release.yaml`, whose
   finalizer has the helm-controller uninstall the chart, then the PVCs in
   `monitoring`, which Helm and the Prometheus Operator leave behind, then the
   Service and the Endpoints `kube-prometheus-stack-kubelet` in `kube-system`,
   which the Prometheus Operator writes for its `kubelet` job and no uninstall
   removes. They run whatever the overlay holds and find nothing on a cluster
   deployed without `WITH_PROMETHEUS=true` (see
   [Lab Prometheus stack](infrastructure-manifests.md#lab-prometheus-stack));
   a release delete that runs out exits 1 before any claim is deleted. When the
   overlay has a `dizzy/` kustomization (see
   [Lab dizzy stack](infrastructure-manifests.md#lab-dizzy-stack)), the dizzy
   stack follows, by name: the HelmReleases `dizzy-victoria-metrics` and
   `dizzy-grafana` in `dizzy`, whose finalizer has the helm-controller
   uninstall both charts, then the HelmRepositories `victoria-metrics` and
   `grafana` in `flux-system`, then the PVCs in `dizzy`, which Helm leaves
   behind; the soak's claim went before step 0. Where the default class has the
   reclaim policy `Delete`, the VictoriaMetrics volume goes with its claim. A
   HelmRelease delete that runs out exits 1 before any claim is deleted.
4. The PVCs in `shared-services` and `openstack`. The openbao-operator chart's
   admission policy denies deleting its managed PVCs until step 3 has
   uninstalled the chart.
5. The FluxInstance, so the flux-operator uninstalls the toolkit.
6. The `flux-system` namespace and the flux-operator's ClusterRoles and
   ClusterRoleBinding.
7. The namespaces of `deploy/bases/operators/namespaces.yaml`, `envoy-gateway-system`,
   `headlamp-system`, `chaos-mesh`, `dizzy` and `rook-ceph`. Then every ClusterRole, ClusterRoleBinding,
   MutatingWebhookConfiguration and ValidatingWebhookConfiguration whose label
   `helm.toolkit.fluxcd.io/namespace` names one of these namespaces or
   `flux-system`. The helm-controller sets that label, the namespace of the
   HelmRelease, on every object it renders, hooks included. Helm does not track
   a hook object as part of its release, so no uninstall removes one:
   `gateway-helm` 1.9.2 leaves the ClusterRole and the ClusterRoleBinding
   `envoy-gateway-gateway-helm-certgen:envoy-gateway-system` and the
   MutatingWebhookConfiguration
   `envoy-gateway-topology-injector.envoy-gateway-system`. The read runs once
   the namespaces are gone, when no HelmRelease is left to own such an object.
   Each object is logged as `Chart leftover: <kind>.<group>/<name>` before it is
   deleted, and a read that fails exits 1 with kubectl's error. Then the Leases
   `cert-manager-cainjector-leader-election` and `cert-manager-controller` in
   `kube-system`, on which cert-manager's cainjector and controller elect their
   leader. The chart keeps them outside the `cert-manager` namespace, so the
   namespace delete leaves them, and a cainjector deployed within the lease
   duration waits for the old holder's Lease before it injects the webhook's
   CA. They go after the namespaces because a cert-manager pod that still runs
   writes its Lease again.
8. The CRDs of the stack's API groups (the cert-manager, External Secrets,
   MariaDB, Memcached, OpenBao, Garage, RabbitMQ, Gateway API, Envoy Gateway,
   Prometheus Operator, CobaltCore OpenStack, K-ORC, Flux and flux-operator
   groups, `kvm.cloud.sap`, whose CRDs the lab hypervisors' charts install and
   Helm leaves behind, `chaos-mesh.org`, whose CRDs the Chaos Mesh chart
   installs from its `crds/` and Helm never deletes, and `ceph.rook.io`,
   `objectbucket.io` and `csi.ceph.io`: the `rook-ceph` chart marks its CRDs
   `helm.sh/resource-policy: keep`, and `csi.ceph.io` holds the one CRD `ceph/`
   applies for the operator's watch, which its uninstall leaves).

In `kube-system` it deletes only the `maint-<node>` objects of step 0, the
`csi-driver-nfs` HelmRelease of step 2 with its chart, the Service and the
Endpoints `kube-prometheus-stack-kubelet` of step 3, and the two cert-manager
Leases of step 7. It never names `firewall`, `metallb-system`
or `default`, nor a CRD of the platform (`autoscaling.k8s.io`,
`cert.gardener.cloud`, `dns.gardener.cloud`, `crd.projectcalico.org`,
`metallb.io`). Every delete ignores absence, so a second run finds nothing and
exits 0. A delete that does not finish within `TEARDOWN_TIMEOUT` seconds exits
1 with the objects kubectl names, and so does a final count of stack CRDs,
stack namespaces or cluster-scoped chart objects above zero. Each chart object
still present is logged as `Still present: <kind>.<group>/<name>`. The teardown
selects the chart objects by label and names none of them: the Envoy Gateway
release floats inside `>=1.9.2 <2.0.0`, so Flux can install a chart whose hook
objects carry other names.

The startup API check and the Lease delete were run on the metal-stack lab
(shoot `forge`) on 2026-10-03, from commit `36a34e4b`.
`EXTERNAL_CLUSTER=true WITH_CONTROLPLANE=true make deploy-infra` exited 0, and
`kubectl get events -n cert-manager --field-selector involvedObject.name=cert-manager-startupapicheck`
listed the Job's `Completed` event. In that deploy cainjector waited 87 seconds
for the Lease an earlier stack had left in `kube-system`, and the cert-manager
release was `Ready` 97 seconds after its pods started.
`EXTERNAL_CLUSTER=true make teardown-infra` exited 0, and
`kubectl get lease -n kube-system cert-manager-cainjector-leader-election cert-manager-controller`
answered `NotFound` for both names. The same deploy, started one second after
the teardown's `=== Done ===` line, exited 0, and none of its 22 HelmReleases
had a `Stalled` condition with status `True`. Its cainjector took the Lease on
the first attempt, and the cert-manager release was `Ready` 18 seconds after
its pods started.

### `make install-test-deps`

Installs pinned versions of chainsaw, flux, kind, and kubectl by running
`hack/install-test-deps.sh`. Idempotent — skips tools already installed at the
correct version. Installs to `$INSTALL_DIR` (default: `~/.local/bin`).

### `make e2e`

Runs all Chainsaw E2E tests: `chainsaw test --config tests/e2e/chainsaw-config.yaml tests/e2e/`.
Produces JUnit XML reports in `_output/reports/`.

## Deployment Sequence

`hack/deploy-infra.sh` runs eight steps and logs each as
`=== Step n/8: ... ===`. The figure shows them with the waits between them,
the two cluster modes and the step each opt-in changes. The list under the
figure describes every step under its number.

![The run of make deploy-infra as eight numbered steps from top to bottom, with the opt-ins beside the step each one changes. Before Step 1 the script runs its preflight checks and, in kind mode, loads the kernel modules some opt-ins need. Step 1 forks: kind mode creates the cluster from hack/kind-config.yaml or keeps the one that exists, and EXTERNAL_CLUSTER=true creates none and checks the cluster of the current context. Step 2 installs the flux-operator, the Namespaces and the FluxInstance, waits for the FluxInstance to be Ready, and installs the Gateway API and Envoy Gateway CRDs. Step 3 applies the base overlay, deploy/overlays/kind/base or base/ of EXTERNAL_OVERLAY. Step 4 waits for the releases in four phases: cert-manager and its webhook, the four TLS prerequisites, the infrastructure releases, and the Kustomization rabbitmq-cluster-operator. Once the operator CRDs are registered, Step 5 applies the infrastructure overlay and waits for the Gateway openstack-gw to be Programmed. Step 6 waits for the OpenBao pods to run. Step 7 initialises, unseals and configures OpenBao and waits for its pods to be Ready. Step 8 waits for the ExternalSecrets keystone-admin, keystone-db and mariadb-root-password. After Step 8 the script waits for the proving OpenBao instance, for Garage and, without a ControlPlane, for the MariaDB openstack-db. The opt-in boxes: KIND_HOST_PORT, KIND_CONFIG, SKIP_KIND_CREATE and WITH_REGISTRY_CACHE act on the cluster creation. WITH_CHAOS_MESH, WITH_PROMETHEUS, WITH_DIZZY, WITH_NFS, WITH_CEPH, WITH_METRICS_SERVER, WITH_VPA and WITH_FRR_K8S each add an overlay in Step 3 and a release to the wait of Step 4. WITH_CEPH also applies ceph/cluster in Step 5 and, after Step 8, waits for the Ceph cluster and syncs its client keys. WITH_CONTROLPLANE resumes the service-operator releases in Step 3, leaves MariaDB, Memcached and the three ExternalSecrets out of Step 5, skips the wait of Step 8, and ends with the operator stack Ready and a dry-run of the ControlPlane admitted. WITH_MESSAGING adds a RabbitMQ broker after Step 5.](../../diagrams/deploy-infra-run.svg)

Before Step 1 the script runs its preflight checks: the tools on the `PATH`
(`docker`, `kind`, `kubectl` and `jq`, under `EXTERNAL_CLUSTER=true` only
`kubectl` and `jq`), the flag combinations it refuses, and under
`EXTERNAL_CLUSTER=true` the directories of the overlay. In kind mode it then
runs `modprobe` on the host for `WITH_CHAOS_MESH`, `WITH_OVN_KERNEL_MODULES`
and `WITH_NFS`.

1. **Create or check the cluster.** In kind mode the script creates the
   cluster from `hack/kind-config.yaml`, or keeps a cluster of that name, and
   then caps the `RLIMIT_NOFILE` of containerd on every node. Under
   `EXTERNAL_CLUSTER=true` it creates none and checks the current context for
   a default StorageClass, a Ready node and no `node-local-dns` DaemonSet.
   Under `WITH_NFS=true` it also checks for no `CSIDriver` `nfs.csi.k8s.io` of
   another installer and for a node network that holds every node. Before
   Step 2 the script refuses a cluster deployed before the relocation to
   `shared-services`, and under `WITH_REGISTRY_CACHE=true` it starts the
   pull-through caches.
2. **Install Flux.** `kubectl apply -f` of the flux-operator `install.yaml`,
   of `deploy/bases/operators/namespaces.yaml` and of
   `deploy/bases/flux/fluxinstance.yaml`. `wait_for_fluxinstance` polls the
   `Ready` condition for `HELMRELEASE_TIMEOUT` seconds. Two CRD installs
   follow, each a `kubectl apply --server-side` of an upstream file:
   - Install Gateway API standard CRDs, from `standard-install.yaml` of
     `GATEWAY_API_VERSION`, whose default matches `go.mod`. The
     keystone-operator watches `HTTPRoute`. The install is skipped when all
     ten standard-channel CRDs of the pinned bundle exist at that version, a
     newer one or an unversioned one. It never downgrades, and it upgrades a
     complete set that is older than the pin in place. The bundle also ships
     the `safe-upgrades` ValidatingAdmissionPolicy, which denies applying
     experimental-channel CRDs over the standard channel.
   - Install Envoy Gateway CRDs (`gateway.envoyproxy.io`), from
     `envoy-gateway-crds.yaml` of `ENVOY_GATEWAY_VERSION`, which stays inside
     the SemVer range of the `envoy-gateway` chart. The HelmRelease runs with
     `crds.enabled: false`: its bundled CRD copy carries the experimental
     Gateway API channel, which the policy above refuses. This install is
     therefore the only owner of the group. It is skipped when all eight CRDs
     exist, because they carry no version annotation to compare.
3. **Apply the base overlay**, `deploy/overlays/kind/base/` or `base/` of
   `EXTERNAL_OVERLAY`: the Namespaces, the Flux sources, the HelmReleases and
   the two Flux Kustomizations of `deploy/bases/operators/`, and what the kind
   overlay adds, among it the `envoy-gateway` HelmRelease, `GatewayClass/envoy`
   and `Gateway/openstack-gw` on port 443. The production
   `deploy/bases/operators/` ships no Gateway, and the lab overlay inherits this
   one. Still in Step 3:
   - Each of `WITH_CHAOS_MESH`, `WITH_PROMETHEUS`, `WITH_DIZZY` and `WITH_NFS`
     applies the directory of its name under `deploy/overlays/kind/` or under
     `EXTERNAL_OVERLAY`. `WITH_METRICS_SERVER`, `WITH_VPA` and `WITH_FRR_K8S`
     apply `deploy/overlays/kind/metrics-server`, `deploy/overlays/kind/vpa` and
     `deploy/overlays/kind/frr-k8s`, in kind mode only. Under
     `EXTERNAL_CLUSTER=true` the script waits for the rollout of the
     DaemonSets `chaos-mesh-modules` and `nfs-client-modules`, and under
     `WITH_NFS=true` in both modes for the rollout of `nfs-server`.
   - `WITH_CEPH=true`, under `EXTERNAL_CLUSTER=true` alone, applies `ceph/` of
     `EXTERNAL_OVERLAY`: the Namespace `rook-ceph` and the Rook operator's
     HelmRepository and HelmRelease.
   - `WITH_CONTROLPLANE=true` with `CONTROLPLANE_OPERATORS=flux` resumes the
     nine service-operator HelmReleases and the `k-orc` Kustomization. The
     `c5c3-operator` HelmRelease stays suspended from the base apply until
     the `WITH_CONTROLPLANE` step has seen `k-orc` Ready, so the operator pod
     first starts with the K-ORC CRDs installed. Every other run suspends
     the `c5c3-operator` HelmRelease and the `k-orc` Kustomization with their
     sources. `INFRA_ONLY=true` suspends all ten operator HelmReleases and
     scales their Deployments to zero.
4. **Wait for the releases**, in four phases:
   - Phase 1: `cert-manager` is Ready (`HELMRELEASE_TIMEOUT`). Then the
     cert-manager webhook has to admit a server-side dry-run of
     `cluster-issuer.yaml` (`WEBHOOK_TIMEOUT`). On an install the startup API
     check of the release already holds Ready until the webhook admits a
     request. The dry-run is the script's own gate for an upgrade, which runs
     no hook, and for an overlay that turns the check off.
   - Phase 2: applies the four TLS prerequisites
     `cluster-issuer.yaml`, `openbao-ca-issuer.yaml`, `openbao-tls-cert.yaml`
     and `db-ca-issuer.yaml` from `deploy/bases/infrastructure/`, which
     OpenBao and MariaDB require before startup.
   - Phase 3: `prometheus-operator-crds`, `openbao`, `mariadb-operator-crds`,
     `mariadb-operator`, `external-secrets`, `memcached-operator`,
     `envoy-gateway`, `garage-operator` and `openbao-operator` are Ready
     (`HELMRELEASE_TIMEOUT`), and with them the release of every opt-in
     overlay of Step 3, `rook-ceph` under `WITH_CEPH=true`, whose chart
     registers the Rook CRDs. `WITH_PROMETHEUS=true` raises the wait to at
     least 1200 seconds.
   - Phase 3b: `kustomization/rabbitmq-cluster-operator` is Ready. The
     RabbitMQ Cluster Operator arrives as a Flux Kustomization, which the
     HelmRelease wait cannot see. This wait fails the run on every cluster,
     because a ControlPlane projects a `RabbitmqCluster` for
     `spec.infrastructure.messaging`. The script also waits for the
     `messaging-topology-operator` Kustomization, which provides the Vhost,
     User and Permission CRDs that RabbitMQVhost orders use. It then requires
     every image in `rabbitmq-system` to be pinned by digest. Under
     `WITH_PROMETHEUS=true` it turns on the ServiceMonitor of the nine service
     operators.
5. **Apply the infrastructure overlay**, `deploy/overlays/kind/infrastructure/` or
   `infrastructure/` of `EXTERNAL_OVERLAY`. The step starts with
   `wait_for_crds` (`POD_TIMEOUT`) on ten operator CRDs: `memcacheds`,
   `externalsecrets`, `clustersecretstores`, `mariadbs`, `envoyproxies`, the
   three Garage kinds, `openbaoclusters` and `rabbitmqclusters.rabbitmq.com`.
   The overlay holds the ClusterIssuers, the CA certificates, the Gateway
   certificates that `selfsigned-cluster-issuer` signs (the one for
   `keystone.127-0-0-1.nip.io` among them), the NodePort `EnvoyProxy` on
   31443, the MariaDB, Memcached and Garage CRs, the proving `OpenBaoCluster`
   and the ESO resources. Under `WITH_CONTROLPLANE=true` the script applies
   the render without `MariaDB`, `Memcached` and the three ExternalSecrets of
   Step 8. Under `WITH_CEPH=true` it then waits for the CRDs
   `cephclusters`, `cephblockpools` and `cephclients` of `ceph.rook.io`
   (`POD_TIMEOUT`) and applies `ceph/cluster/` of `EXTERNAL_OVERLAY`. Under
   `WITH_MESSAGING=true` it then applies `deploy/overlays/kind/messaging`
   and waits for `rabbitmqcluster/shared-rabbitmq`. The step ends with
   `wait_for_gateway_programmed`, which polls `Programmed=True` on
   `Gateway/openstack-gw` (`HELMRELEASE_TIMEOUT`): the Gateway is programmed
   only once the `EnvoyProxy` of this overlay exists.
6. **Wait for OpenBao pods** to reach `Running` (`POD_TIMEOUT`); they become
   Ready only after Step 7 initializes and unseals them.
7. **Bootstrap OpenBao.** `openbao_init_unseal` initialises and unseals it.
   `openbao_bootstrap` then runs `setup-secret-engines.sh`, `setup-auth.sh`,
   `setup-policies.sh` and `write-bootstrap-secrets.sh` from
   `deploy/bases/shared-openbao/bootstrap/`. Under `WITH_CONTROLPLANE=true` the last one
   seeds the paths of `openstack/<CONTROLPLANE_NAME>`. The step ends when the
   OpenBao pods are Ready (`POD_TIMEOUT`), and the script asks ESO to validate
   `openbao-cluster-store` again.
8. **Wait for the ExternalSecrets** `keystone-admin`, `keystone-db` and
   `mariadb-root-password` to sync (`EXTERNALSECRET_TIMEOUT`). The script
   first provisions the tenant store of the `openstack` namespace with
   `setup-eso-tenant.sh`. Under `WITH_CONTROLPLANE=true` the step waits for
   nothing: Step 5 left the three out, and the c5c3-operator projects the
   credentials of each ControlPlane.

After Step 8 the script un-pauses the proving `OpenBaoCluster` and waits for
it to be `Available`, and it waits for the Garage ExternalSecrets and for
`garagecluster/garage` to reach the phase `Running`. Under `WITH_CEPH=true`
it then waits up to `CEPH_TIMEOUT` seconds for the CephCluster `rook-ceph` to
be `Ready` with `HEALTH_OK` and one ready OSD per device, and hands the two
client keys to `openstack` through OpenBao: it forces the two SecretStores,
the two PushSecrets and the two ExternalSecrets of `ceph/cluster/` and waits
for each. A standalone run ends when `mariadb/openstack-db` is Ready.

A run under `WITH_CONTROLPLANE=true` ends with the ControlPlane admission
instead. On the `flux` path, unless `INFRA_ONLY=true`, it waits for
`kustomization/k-orc`, for the ten operator HelmReleases
(`HELMRELEASE_TIMEOUT`) and for one CRD per operator (`POD_TIMEOUT`). Then a
server-side dry-run of the ControlPlane manifests has to be admitted or
denied by the API server (`WEBHOOK_TIMEOUT`). Under `WITH_CONTROLPLANE_CR=true`
the script probes the bundled CR and applies it once. Otherwise it probes the
render of the overlay's `controlplane/` directory, or the kind
`controlplane.yaml`, and prints the command that applies it by hand.

**Shared development ExternalSecret shims.** The `keystone-admin`,
`keystone-db` and `mariadb-root-password` ExternalSecrets of Step 8 come from
`deploy/bases/devstack/infrastructure/`, imported by both environments. The
production base has none of them. The production `deploy/bases/eso-store/` stack ships only
the `ClusterSecretStore`: in a ControlPlane-based deployment the admin password
is projected per ControlPlane by the c5c3-operator, and a non-kind Flux MariaDB
baseline provides the `mariadb-root-password` Secret itself.

**Why two-phase kustomize?** The base kustomization holds Namespaces and
resources whose CRDs Step 2 has registered: the Flux sources, the HelmReleases,
the two Flux Kustomizations, and on kind the GatewayClass and the Gateway. The
infrastructure kustomization holds resources of the operators those releases
install (ClusterIssuer, MariaDB CR, Memcached CR). Applying them in two phases
prevents `kubectl apply` failures on fresh clusters where the operator CRDs do
not yet exist.

### Steps and phases

This page and [Infrastructure Manifests](infrastructure-manifests.md) count
in five ways:

| Term | Where | Means | In the run above |
| --- | --- | --- | --- |
| Step 1 to Step 8 | this page, the log of the script | the steps of `make deploy-infra` | the numbered boxes |
| Phase 1, 2, 3 and 3b | this page, the log of the script | the four parts of the release wait | inside Step 4 |
| base phase and infrastructure phase, "two-phase kustomize" | both pages | the two kustomize applies | Step 3 and Step 5 |
| "Step 1: Apply base resources", "Step 2: Apply infrastructure resources" | [Deployment](infrastructure-manifests.md#deployment) | the same two applies, by hand on `deploy/bases/operators/` | Step 3 and Step 5 |
| step 0 to step 8, lower case | [`make teardown-infra`](#make-teardown-infra) | the order of the teardown | not part of the run |

### Idempotent Re-runs

Re-running `make deploy-infra` against an existing cluster converges. Each
step detects and skips work it already completed:

- **Step 1** skips cluster creation when the kind cluster already exists.
- The **containerd nofile cap** skips the write, the containerd restart, and the
  node-Ready wait only when the node's drop-in *and* the limit the running
  containerd reports both already match. Checking the drop-in alone would
  permanently skip a node whose write was applied but whose restart failed, leaving
  containerd uncapped behind a clean-looking deploy.
- **Gateway API CRDs** are skipped when all ten standard-channel CRDs are
  present (see the sequence above).
- The **kustomize overlays** and **TLS prerequisites** re-apply convergently
  (`kubectl apply` / upserts).
- **OpenBao init, unseal, and bootstrap** detect completed work: initialized
  and unsealed checks, enable-if-missing for engines/auth/policies, and
  write-if-missing for the bootstrap secrets.
- Additional `WITH_*` opt-ins on a re-run install only the newly enabled
  components; the already-deployed ones are left untouched.
- Removing a previously enabled flag does **not** uninstall that component —
  cleanup is `make teardown-infra`'s job.
- `WITH_REGISTRY_CACHE` needs a cluster created with the flag; enabling it on a
  pre-existing cluster leaves the mirrors inert and prints a warning.
- `WITH_CONTROLPLANE` changes ownership of MariaDB/Memcached on a provisioned
  standalone stack. Start from a fresh cluster for this mode change.

## Kustomize Overlay Structure

The catalog under `deploy/bases/` owns the reusable manifests, bootstrap assets
and access chart directly. Older implementation directories and aliases are removed.
Kind and metal-stack are sibling overlays under `deploy/overlays/`. Both
compose the shared development stages under `deploy/bases/devstack` and the
shared addon bases; environment-specific gateways and storage stay in overlays. The figure
shows these compositions and who applies each directory. Arrows show which
base imports each directory through `resources`; they say nothing about
readiness or reconciliation order. The table lists
every directory under `deploy/` that holds a `kustomization.yaml`, with the
bases it lists under `resources`.

![Deployment composition: canonical bases own their manifests directly, including Flux, operators, TLS, shared OpenBao, ESO and target-cluster access. Both kind and metal-stack independently import the shared devstack controller and infrastructure bases plus shared addon bases. Kind adds local gateway, NodePort and storage settings; metal-stack adds public gateway, Gardener metadata, persistence and node preparation. Prometheus has one shared chart/dashboard base without a Namespace; the standalone kind entry point adds its Namespace. Arrows point from a base to its consumers, not between environments, and do not imply readiness order.](../../diagrams/deploy-overlay-inheritance.svg)

| Directory | Base | Applied by |
| --- | --- | --- |
| `deploy/bases/chaos-mesh` | none | included by environment overlays; shared definitions |
| `deploy/bases/controlplane-operator` | none | after its controller and secret dependencies are ready |
| `deploy/bases/devstack/base` | `deploy/bases/operators`, `deploy/bases/flux`, `deploy/bases/shared-openbao`, `deploy/bases/controlplane-operator` | included by environment overlays; shared definitions |
| `deploy/bases/devstack/infrastructure` | `deploy/bases/infrastructure` | included by environment overlays; shared definitions |
| `deploy/bases/dizzy` | none | included by environment overlays; shared definitions |
| `deploy/bases/eso-store` | none | after OpenBao bootstrap and ESO are ready; also composed by reference infrastructure |
| `deploy/bases/flux` | none | bootstrap after flux-operator is installed; owns FluxInstance |
| `deploy/bases/hypervisor-fixtures` | none | included by environment overlays; shared definitions |
| `deploy/bases/infrastructure` | `deploy/bases/tls`, `deploy/bases/eso-store` | a person, once the operators have installed their CRDs |
| `deploy/bases/messaging` | none | included by environment overlays; shared definitions |
| `deploy/bases/nfs` | none | included by environment overlays; shared definitions |
| `deploy/bases/operators` | `deploy/bases/operators/sources`, `deploy/bases/operators/releases` | Flux after its controllers/APIs exist; owns namespaces, sources and operator reconciliation objects |
| `deploy/bases/operators/releases` | none | included by the operator base; controller releases only |
| `deploy/bases/operators/sources` | none | included by the operator base; canonical source catalog |
| `deploy/bases/prometheus` | none | included by environment overlays; shared definitions |
| `deploy/bases/shared-openbao/bootstrap` | none | an environment overlay that packages scripts for its bootstrap Jobs |
| `deploy/bases/shared-openbao` | none | after server TLS; environment supplies storage settings and bootstrap |
| `deploy/bases/shared-openbao/policies` | none | an environment overlay that packages policies for its bootstrap Jobs |
| `deploy/bases/tls` | none | after cert-manager is ready; also composed by reference infrastructure |
| `deploy/examples/base-customization/operators` | `deploy/bases/operators` | a deployment repository; example Keystone controller resource overrides |
| `deploy/examples/base-customization/shared-openbao` | `deploy/bases/shared-openbao` | a deployment repository after replacing the example storage class |
| `deploy/examples/sizing-overlay/infrastructure` | `deploy/bases/infrastructure` | nothing: the second phase of that template |
| `deploy/examples/sizing-overlay` | `deploy/bases/operators`, `deploy/bases/flux`, `deploy/bases/shared-openbao`, `deploy/bases/controlplane-operator` | nothing: a template to copy ([Sizing and placement overrides](infrastructure-manifests.md#sizing-and-placement-overrides)) |
| `deploy/overlays/kind/base` | `deploy/bases/devstack/base` | `make deploy-infra`, Step 3 |
| `deploy/overlays/kind/chaos-mesh` | `deploy/bases/chaos-mesh` | Step 3 under `WITH_CHAOS_MESH=true` |
| `deploy/overlays/kind/controlplane` | none | a person, as the file `controlplane.yaml` ([Quick Start (ControlPlane)](../../quick-start-controlplane.md)), or the script under `WITH_CONTROLPLANE_CR=true` |
| `deploy/overlays/kind/dizzy` | `deploy/bases/dizzy` | Step 3 under `WITH_DIZZY=true` |
| `deploy/overlays/kind/fake-compute` | none | a person ([Run a Fake Compute for Testing](../../guides/nova/run-a-fake-compute-for-testing.md)) |
| `deploy/overlays/kind/frr-k8s` | none | Step 3 under `WITH_FRR_K8S=true`, in kind mode only |
| `deploy/overlays/kind/hypervisor-operator-fixtures` | `deploy/bases/hypervisor-fixtures` | a person ([Connect a Compute Cluster](../../guides/nova/connect-a-compute-cluster.md)) |
| `deploy/overlays/kind/infrastructure` | `deploy/bases/devstack/infrastructure` | `make deploy-infra`, Step 5 |
| `deploy/overlays/kind/messaging` | `deploy/bases/messaging` | after the apply of Step 5 under `WITH_MESSAGING=true`, in both cluster modes |
| `deploy/overlays/kind/metrics-server` | none | Step 3 under `WITH_METRICS_SERVER=true` or `WITH_VPA=true`, in kind mode only |
| `deploy/overlays/kind/nfs` | `deploy/bases/nfs` | Step 3 under `WITH_NFS=true` |
| `deploy/overlays/kind/prometheus` | `deploy/bases/prometheus` | direct consumers that need the Namespace; included by `prometheus-managed` |
| `deploy/overlays/kind/prometheus-managed` | `deploy/bases/prometheus` | Step 3 under `WITH_PROMETHEUS=true`, leaving Namespace ownership to the base |
| `deploy/overlays/kind/vpa` | none | Step 3 under `WITH_VPA=true`, in kind mode only |
| `deploy/overlays/metal-stack/base` | `deploy/bases/devstack/base` | Step 3 under `EXTERNAL_CLUSTER=true` |
| `deploy/overlays/metal-stack/ceph/cluster` | none | Step 5 under `EXTERNAL_CLUSTER=true` and `WITH_CEPH=true` |
| `deploy/overlays/metal-stack/ceph` | none | Step 3 under `EXTERNAL_CLUSTER=true` and `WITH_CEPH=true` ([Lab Ceph](infrastructure-manifests.md#lab-ceph)) |
| `deploy/overlays/metal-stack/chaos-mesh` | `deploy/bases/chaos-mesh` | Step 3 under `EXTERNAL_CLUSTER=true` and `WITH_CHAOS_MESH=true` |
| `deploy/overlays/metal-stack/controlplane` | none | a person ([Quick Start (metal-stack)](../../quick-start-metal-stack.md)) |
| `deploy/overlays/metal-stack/controlplane-nfs` | `deploy/overlays/metal-stack/controlplane` | a person, over `controlplane/` on a lab deployed with `WITH_NFS=true` as well ([Lab ControlPlane](infrastructure-manifests.md#lab-controlplane)) |
| `deploy/overlays/metal-stack/dizzy` | `deploy/bases/dizzy` | Step 3 under `EXTERNAL_CLUSTER=true` and `WITH_DIZZY=true` |
| `deploy/overlays/metal-stack/dizzy-soak` | none | `make dizzy-soak-start` ([Lab dizzy soak](infrastructure-manifests.md#lab-dizzy-soak)) |
| `deploy/overlays/metal-stack/hypervisor` | `deploy/overlays/metal-stack/migration-ports` | a person, after the ControlPlane |
| `deploy/overlays/metal-stack/hypervisor-fixtures` | `deploy/bases/hypervisor-fixtures` | a person, after the ControlPlane |
| `deploy/overlays/metal-stack/infrastructure` | `deploy/bases/devstack/infrastructure` | Step 5 under `EXTERNAL_CLUSTER=true` |
| `deploy/overlays/metal-stack/migration-ports` | none | a person, and as the base of `hypervisor/` |
| `deploy/overlays/metal-stack/nfs` | `deploy/bases/nfs` | Step 3 under `EXTERNAL_CLUSTER=true` and `WITH_NFS=true` |
| `deploy/overlays/metal-stack/probe` | none | a person ([Node probe](infrastructure-manifests.md#node-probe)) |
| `deploy/overlays/metal-stack/prometheus` | `deploy/bases/prometheus` | Step 3 under `EXTERNAL_CLUSTER=true` and `WITH_PROMETHEUS=true` |

The overlays reference the production FluxCD manifests as their base and apply
strategic merge patches to reduce resource requirements for a single-node kind
cluster. With the ControlPlane on the `Minimal` sizing profile, the full stack
requests at most 4 CPU and 16 GiB of memory, which the
[node budget gate](../testing/controlplane-e2e-tests.md#node-budget-link-6z)
of the `e2e-controlplane` job enforces.

### Base Overlay Patches (OpenBao)

| Setting | Production | Kind |
| --- | --- | --- |
| Replicas | 3 (HA) | 1 (standalone) |
| HA enabled | `true` | `false` |
| Raft config | `retry_join` with 3 peers | No `retry_join` (standalone) |
| Storage class | environment-selected | `standard` |
| CPU request | `250m` | `100m` |

### Base Overlay Patches (operators and Flux)

| Setting | Production | Kind |
| --- | --- | --- |
| Operator HelmReleases (`spec.values.replicas`) | `2` (chart default) | `1` |
| Flux controllers (CPU request) | `100m` (upstream manifests) | `25m`, through `spec.kustomize.patches` on the FluxInstance |

The overlay applies all ten operator HelmReleases suspended: the nine service
operators and `c5c3-operator`. `hack/deploy-infra.sh` resumes them on the
`CONTROLPLANE_OPERATORS=flux` path. If you apply `deploy/overlays/kind/base`
without the script, resume the c5c3-operator yourself:

```bash
kubectl patch helmrelease c5c3-operator -n c5c3-system --type merge -p '{"spec":{"suspend":false}}'
```

The patches lower requests and change no limit.

### Infrastructure Overlay Patches

**MariaDB CR (`openstack-db`):**

| Setting | Production | Kind |
| --- | --- | --- |
| Replicas | 3 | 1 |
| Galera | enabled | disabled |
| MaxScale | `openstack-db-maxscale` CR, 2 replicas | CR deleted, no `maxScaleRef` |
| Storage class | `ceph-rbd` | `standard` |
| Resources | operator defaults (none) | memory request and limit `1Gi`, no CPU |
| `max_connections` (`spec.myCnf`) | `1000` | `1000`, kept from the base |

The memory request takes the single database out of the BestEffort class, which
the kernel OOM killer drains first when parallel e2e suites exhaust the memory
of the kind node. Every service workload already requests between 368Mi and
2256Mi of memory (912Mi for an API pod of two uWSGI processes of four threads), and no service container carries a default CPU limit. The CPU
fields stay unset on purpose: a 500m request left pods Pending in the Keystone
E2E job (#970), and a limit would throttle the liveness probe the overlay relaxes.

**Memcached CR (`openstack-memcached`):**

| Setting | Production | Kind |
| --- | --- | --- |
| Replicas | 3 | 1 |

cert-manager, mariadb-operator and ESO are not patched — they are single-replica or
stateless by default. The memcached-operator release gets one patch,
`webhook.enabled: false`.

### Lab Overlay Patches

```text
deploy/overlays/metal-stack/
├── base/
│   └── kustomization.yaml          References ../../../kind/base/
│                                    Patches OpenBao HelmRelease → removes the storage class,
│                                    every Namespace → Gardener apiserver-proxy opt-out label
│                                    and chaos-mesh.org/inject annotation,
│                                    GatewayClass envoy → EnvoyProxy envoy-public,
│                                    Gateway openstack-gw → one HTTPS listener on *.nip.io
├── ceph/                           The Rook operator (#1344), applied in Step 3 under WITH_CEPH=true
│   ├── kustomization.yaml          Lists the four manifests below; no kind base
│   ├── namespace.yaml              Namespace rook-ceph, privileged, Gardener opt-out label
│   ├── source.yaml                 HelmRepository rook-release in flux-system
│   ├── release.yaml                HelmRelease rook-ceph, chart pinned, CSI off
│   ├── csi-clientprofile-crd.yaml  CRD clientprofiles.csi.ceph.io, which the operator watches without a CSI operator
│   └── cluster/                    The Ceph, applied in Step 5 under WITH_CEPH=true
│       ├── kustomization.yaml      Lists the six manifests below
│       ├── cluster.yaml            CephCluster rook-ceph: one mon, one mgr, nine OSDs on Block claims
│       ├── pools.yaml              CephBlockPools volumes and backups, two replicas
│       ├── clients.yaml            CephClients cinder and cinder-backup, aes keys
│       ├── toolbox.yaml            Deployment rook-ceph-tools, Rook's toolbox
│       ├── keys-push.yaml          PushSecrets of the client keys to OpenBao, in rook-ceph
│       └── keys-pull.yaml          ExternalSecrets of the client keys, in openstack
├── chaos-mesh/                     Chaos Mesh (#1221), applied under WITH_CHAOS_MESH=true
│   ├── kustomization.yaml          References ../../../kind/chaos-mesh/
│   │                                Patches the Namespace → Gardener opt-out label,
│   │                                HelmRelease → enableFilterNamespace: true
│   └── modules-daemonset.yaml      DaemonSet chaos-mesh-modules on every node
├── controlplane/                   The quick start's OVNCentral and ControlPlane CR (#1141), applied by hand
│   ├── kustomization.yaml          Lists the two manifests below
│   ├── ovncentral.yaml             OVNCentral controlplane-ovn, as on the quick-start page
│   └── controlplane-lab.yaml       ControlPlane controlplane with its cinder block on the lab Ceph, plus mtu.physicalNetwork, consoleProxy and hypervisorOperator; hostnames on 127-0-0-1.nip.io, which the quick start replaces
├── controlplane-nfs/               The NFS variant of controlplane/, applied by hand in Part 3 of the quick start
│   └── kustomization.yaml          References ../controlplane/; a JSON patch adds nfs1 beside ceph1
├── dizzy/                          The dizzy metrics stack (#1225), applied under WITH_DIZZY=true
│   └── kustomization.yaml          References ../../../kind/dizzy/
│                                    Patches the Namespace → Gardener opt-out label,
│                                    VictoriaMetrics HelmRelease → 10Gi volume, ClusterIP Service,
│                                    HTTPRoute dizzy-grafana → no sectionName
├── dizzy-soak/                     The dizzy soak (#1274), applied by make dizzy-soak-start
│   ├── kustomization.yaml          Lists the three manifests below
│   ├── identity.yaml               K-ORC Domain, Project, User, Role and RoleAssignment of the user dizzy-soak
│   ├── rbac.yaml                   ServiceAccount, read-only ClusterRole and ClusterRoleBinding
│   ├── reports-pvc.yaml            Claim dizzy-soak-reports, 5Gi, no storage class
│   ├── job.yaml                    Job dizzy-soak, outside the kustomization, created by start
│   └── scenario.yaml               dizzy's mix small profile with the lab's names, outside the kustomization
├── hypervisor/                     The two workers as KVM hypervisors (#1142), applied by hand
│   ├── kustomization.yaml          Lists ../migration-ports and the seven manifests below; the apply order and node labels in its header
│   ├── libvirt-ca.yaml             The libvirt migration CA and Issuer nova-hypervisor-agents-ca-issuer
│   ├── libvirt-configmap.yaml      host-prepare.sh, libvirtd.sh, ceph-secret.sh, libvirtd.conf, qemu.conf
│   ├── libvirt-daemonset.yaml      DaemonSet libvirt on the pool's nodes
│   ├── compute.yaml                OVNChassis, NeutronMetadataAgent, NovaCompute
│   ├── sources.yaml                OCIRepository of each chart, digest-pinned
│   ├── hvo-release.yaml            HelmRelease openstack-hypervisor-operator
│   └── kna-release.yaml            HelmRelease kvm-node-agent
├── hypervisor-fixtures/
│   └── kustomization.yaml          References ../../../kind/hypervisor-operator-fixtures/
│                                    Deletes VolumeType, Network and Subnet
├── infrastructure/
│   ├── kustomization.yaml          References ../../../kind/infrastructure/ and the two manifests below
│   │                                Patches MariaDB CR, GarageCluster → removes the storage class,
│   │                                removes the EnvoyProxy envoy-nodeport and the *-nip-io-tls Certificates
│   ├── envoy-public.yaml           EnvoyProxy envoy-public, a LoadBalancer Service (#public-gateway)
│   ├── lab-ca.yaml                 Certificate lab-ca (a CA constrained to nip.io) and ClusterIssuer lab-ca-issuer
│   └── gateway-certificate.yaml    Template of the Certificate openstack-gw-tls, applied by Step 5 for *.<a-b-c-d>.nip.io
├── migration-ports/                The reservation of QEMU's migration ports (#1189), applied by hand
│   ├── kustomization.yaml          Lists the two manifests below
│   ├── namespace.yaml              Namespace hypervisor-system, labelled and annotated like base/
│   └── reservation-daemonset.yaml  DaemonSet migration-port-reservation on every node
├── nfs/                            The NFS server and csi-driver-nfs (#1196), applied under WITH_NFS=true
│   ├── kustomization.yaml          References ../../../kind/nfs/
│   │                                Patches the export claim → 100Gi, no storage class
│   ├── client-modules-daemonset.yaml  DaemonSet nfs-client-modules on every node
│   └── client-policy.yaml          NetworkPolicy template, outside the kustomization:
│                                    only the node network reaches the server on 2049
├── probe/                          Node probe and NFS module load test, applied by hand
│   ├── kustomization.yaml          Lists node-probe.yaml alone
│   ├── node-probe.yaml             Read-only node probe Job (#1139)
│   └── nfs-module-load.yaml        NFS module load test Job (#1194), outside the kustomization
└── prometheus/                     kube-prometheus-stack (#1226), applied under WITH_PROMETHEUS=true
    ├── kustomization.yaml          References ../../../kind/prometheus/
    │                                Deletes the Namespace, patches the HelmRelease →
    │                                four scrape jobs off, 7d on a 10Gi volume, ruleSelector {}, 1Gi/2Gi
    └── hypervisor-operator.json    Grafana dashboard Hypervisor Operator, read by the configMapGenerator
```

`EXTERNAL_CLUSTER=true` applies `base/` in Step 3 and `infrastructure/` in
Step 5 in place of the kind overlays, under `WITH_NFS=true` it applies
`nfs/` in Step 3 in place of `deploy/overlays/kind/nfs`, under
`WITH_CHAOS_MESH=true` `chaos-mesh/` in place of `deploy/overlays/kind/chaos-mesh`,
under `WITH_DIZZY=true` `dizzy/` in place of `deploy/overlays/kind/dizzy`, and under
`WITH_PROMETHEUS=true` `prometheus/` in place of `deploy/overlays/kind/prometheus-managed`.
Each composes its shared base directly; the lab does not inherit the kind
overlay. Shared controller sizing and instance defaults are applied in both environments. Under `WITH_CEPH=true` it applies `ceph/` in Step 3 and `ceph/cluster/`
in Step 5; neither has a kind overlay, and the kind mode refuses the flag. It removes the storage class, labels the Namespaces with Gardener's
apiserver-proxy opt-out and annotates them for Chaos Mesh, turns on Chaos
Mesh's namespace filter, loads the NFS and NetworkChaos kernel modules in
pods, keeps the dizzy metrics on a volume behind a ClusterIP Service, leaves
the Namespace `monitoring` to the base, keeps the Prometheus metrics on a
volume, turns off four scrape jobs and adds the hvo dashboard. It changes
nothing else. The script never applies
`controlplane/`, which the completion hint of
`WITH_CONTROLPLANE=true` names, or `controlplane-nfs/`, which Part 3 of the
quick start applies by hand. Nor does it apply `hypervisor/` or
`hypervisor-fixtures/`, which follow the ControlPlane by hand, or
`dizzy-soak/`, which `make dizzy-soak-start` applies. Every volume of
the lab, the proving `OpenBaoCluster`'s, the NFS export claim, the dizzy
VictoriaMetrics claim, the soak's report claim, the Prometheus claim and the
Ceph's mon and OSD claims included, binds to the cluster's default class,
which Step 1 checks exists.

| Setting | Kind | Lab |
| --- | --- | --- |
| OpenBao storage class (`dataStorage`) | `standard` | the cluster's default class |
| MariaDB storage class | `standard` | the cluster's default class |
| Garage storage class (metadata and data) | `standard` | the cluster's default class |
| Namespace label `apiserver-proxy.networking.gardener.cloud/inject` | absent | `disable` |
| Namespace annotation `chaos-mesh.org/inject` | absent | `enabled` |
| Chaos Mesh namespace filter (`controllerManager.enableFilterNamespace`) | off | on |
| NetworkChaos kernel modules | `modprobe` on the host by the deploy script | the DaemonSet `chaos-mesh-modules` |
| NFS export claim (`nfs-server-exports`) | `standard`, 5Gi | the cluster's default class, 100Gi |
| NFS client modules (`nfs`, `nfsv4`) | `modprobe` on the host by the deploy script | the DaemonSet `nfs-client-modules` |
| Clients admitted to the NFS server's port 2049 | every pod and node | the node network, by the NetworkPolicy `nfs-server-clients` |
| Namespace `dizzy` | no label | the label `apiserver-proxy.networking.gardener.cloud/inject: disable`, no `chaos-mesh.org/inject` annotation |
| VictoriaMetrics Service (`dizzy-victoria-metrics-server`) | NodePort 30428, mapped to host port 8428 | ClusterIP (headless), reached through `kubectl port-forward` on local port 8428 |
| VictoriaMetrics storage | emptyDir | the claim `server-volume-dizzy-victoria-metrics-server-0`, 10Gi on the cluster's default class |
| Namespace `monitoring` | declared by the Prometheus overlay, without labels | not in the render of `prometheus/`; the base overlay declares, labels and annotates it |
| Prometheus scrape jobs | the chart's defaults | `kubeEtcd`, `kubeScheduler`, `kubeControllerManager` and `kubeProxy` off: Gardener runs the first three in the seed, and the chart's kube-proxy Service selects no pod of the shoot |
| Prometheus retention | `6h` | `7d`, bounded by `retentionSize: 8GB` |
| Prometheus storage | emptyDir | a 10Gi volume claim template on the cluster's default class |
| Prometheus rule selector | `release: kube-prometheus-stack` | every PrometheusRule (`ruleSelectorNilUsesHelmValues: false`) |
| Prometheus memory request and limit | `256Mi`, `512Mi` | `1Gi`, `2Gi` |
| Grafana dashboards | Keystone Operator | Keystone Operator and Hypervisor Operator |
| Rook operator (`rook-ceph` chart) | none | `v1.21.0`, pinned, CSI operator off, in the privileged Namespace `rook-ceph` |
| Ceph image and cluster shape | none | `quay.io/ceph/ceph:v20.2.4` by digest; one mon on 10Gi, one mgr, nine OSDs (three per worker) on 100Gi `volumeMode: Block` claims of the default class |
| Ceph pools and clients | none | `volumes` and `backups` at two replicas; `client.cinder` and `client.cinder-backup` with rbd caps on their pool and `aes` keys |
| Ceph key hand-off | none | PushSecrets in `rook-ceph` to `ceph/client-cinder` and `ceph/client-cinder-backup` in OpenBao, ExternalSecrets into `openstack/ceph-client-cinder` and `openstack/ceph-client-cinder-backup` |
| Ceph toolbox | none | the Deployment `rook-ceph-tools` on the cluster's image |
| Everything else | as above | inherited from the kind overlay |

The overlay is described in
[Infrastructure Manifests](infrastructure-manifests.md#lab-overlay).

## Environment Variables

The script accepts these environment variables for deployment behavior and
timeouts:

| Variable | Default | Description |
| --- | --- | --- |
| `CLUSTER_NAME` | `cobaltcore` | Kind cluster name |
| `KIND_HOST_PORT` | `443` | In kind mode, host port mapped to Gateway NodePort `31443`. Set a non-privileged port such as `8443` when the host cannot bind port 443 (for example, macOS Docker Desktop without `vmnetd`, rootless Docker, or Podman). Include the selected port in the OpenStack public endpoint URL. See the [Extended Quick Start](../../quick-start-extended.md) |
| `FLUX_OPERATOR_VERSION` | _pinned in script_ | Tag of the flux-operator `install.yaml` release applied in Step 2; kept in sync by Renovate via a `customManager` on `hack/deploy-infra.sh` |
| `HELMRELEASE_TIMEOUT` | `600` | Seconds to wait for HelmReleases Ready (also bounds the `wait_for_fluxinstance` poll in Step 2) |
| `POD_TIMEOUT` | `300` | Seconds to wait for OpenBao pods Ready |
| `EXTERNALSECRET_TIMEOUT` | `120` | Seconds to wait for ExternalSecrets synced |
| `CEPH_TIMEOUT` | `900` | Seconds `wait_for_ceph_cluster` waits under `WITH_CEPH=true` for the CephCluster `rook-ceph` to be `Ready` with `HEALTH_OK` and at least one ready OSD per device. The OSD preparation on block volumes takes minutes, so `POD_TIMEOUT` is too short. A timeout stops the run with the health details, the conditions and the logs of the OSD prepare pods and the operator |
| `WEBHOOK_TIMEOUT` | `120` | Seconds to wait, after cert-manager is Ready, for its webhook to admit a server-side dry-run of the ClusterIssuer before the Phase-2 TLS prerequisites are applied. Also bounds the second probe, under `WITH_CONTROLPLANE=true`: the wait for the API server to admit or deny a server-side dry-run of the ControlPlane manifests. Under `WITH_CONTROLPLANE_CR=true` it probes the bundled CR before its apply; otherwise, on the `flux` path, it probes the render of the overlay's `controlplane/` directory, or the kind `controlplane/controlplane.yaml` together with the lab's OVNCentral, before the by-hand hint. A timeout stops the run and prints the `c5c3-operator` and `ovn-operator` HelmReleases, pods and pod logs |
| `SKIP_KIND_CREATE` | `false` | Skip kind cluster creation (CI mode where cluster is pre-created) |
| `KIND_CONFIG` | `hack/kind-config.yaml` | The kind config `render_kind_config` starts from. Set it to `hack/kind-config-multinode.yaml` (1 control-plane node + 2 workers) for suites that need more than one schedulable node. Both configs bind the same host ports, so two clusters created from them cannot coexist on one host. A custom config must keep its control-plane node at `nodes[0]`, which is the only node the `KIND_HOST_PORT` override rewrites. Read only on the run that creates the cluster: with `SKIP_KIND_CREATE=true` or an existing cluster of that name the value is ignored and the script warns |
| `OPENBAO_NAMESPACE` | `shared-services` | OpenBao namespace (propagated to the bootstrap scripts, which resolve the same variable in `common.sh`). The script ignores the generic `NAMESPACE` variable because Chainsaw injects `NAMESPACE=<test namespace>` into E2E script steps |
| `INSTALL_DIR` | `~/.local/bin` | Directory for `install-test-deps.sh` to install tools |
| `WITH_CONTROLPLANE` | `false` | When `true`, the c5c3 `ControlPlane` provisions MariaDB/Memcached in managed mode: deploy-infra skips the shared MariaDB/Memcached CRs and seeds the per-CR OpenBao admin-password paths instead |
| `CONTROLPLANE_OPERATORS` | `flux` | How the ControlPlane operator stack is provided (only when `WITH_CONTROLPLANE=true`). `flux` deploys the published c5c3-operator chart + K-ORC Flux source, un-suspends the keystone-, horizon-, glance-, placement-, barbican-, ovn-, neutron-, cinder- and nova-operator releases, and pins the self-built operators' `:latest` images to their current digests via `hack/refresh-operator-image-digests.sh` (per-operator image-digest ConfigMaps consumed via `valuesFrom`; re-run with `make refresh-operator-digests` after a merge). On this path the run fails when the `k-orc` Kustomization is not Ready within `HELMRELEASE_TIMEOUT`, because the c5c3-operator cannot start without the K-ORC CRDs; the error prints the state of the `k-orc` GitRepository and Kustomization. Once that Kustomization is Ready, the run resumes the `c5c3-operator` release. The run then waits for the ten operator HelmReleases (the nine service operators and `c5c3-operator`) to be Ready within `HELMRELEASE_TIMEOUT` and for one primary CRD per operator to be registered within `POD_TIMEOUT`, and fails when either is not; after that it waits up to `WEBHOOK_TIMEOUT` for the API server to admit a server-side dry-run of the ControlPlane manifests. The two waits, and the probe before the by-hand hint, are skipped under `INFRA_ONLY=true`, and preflight refuses `INFRA_ONLY=true` together with `WITH_CONTROLPLANE_CR=true`, because such a cluster runs no operator to admit the bundled CR. `.github/workflows/flux-path.yaml` runs this default every night against `main` ([Scheduled Flux path run](../testing/controlplane-e2e-tests.md#scheduled-flux-path-run)). `external` suspends the Flux stack and expects the operators to be deployed out of band (as the `e2e-controlplane` CI job does with local dev images + `hack/ci-deploy-korc.sh`) |
| `CONTROLPLANE_NAME` | `controlplane` | Name of the ControlPlane CR under `WITH_CONTROLPLANE=true`; the per-CR OpenBao admin-password bootstrap path derives from it, so it must match the applied CR (the `e2e-controlplane` job sets `controlplane-keystone`) |
| `WITH_OVN_KERNEL_MODULES` | `false` | When `true`, `modprobe` `openvswitch` and `geneve` on the host before the cluster is created, so the OVN chassis suites find the datapath and tunnel modules in the kernel the kind nodes share. Linux only, and it needs root or passwordless sudo: without either the script logs a warning and continues |
| `WITH_FRR_K8S` | `false` | When `true`, in kind mode only, apply `deploy/overlays/kind/frr-k8s` in Step 3 (the Namespace `frr-k8s-system`, the HelmRepository and the HelmRelease `frr-k8s`) and append `frr-k8s` to the Phase 3 HelmRelease wait. The release stays inert until a node carries the label `openstack.c5c3.io/frr-k8s=true`; the [BGP Node Substrate](../networking/bgp-node-substrate.md) describes it. Only the literal `true` installs it. `EXTERNAL_CLUSTER=true` refuses it |
| `WITH_CHAOS_MESH` | `false` | When `true`, deploy Chaos Mesh in Step 3 and append `chaos-mesh` to the Phase 3 HelmRelease wait. In kind mode it first runs `modprobe` for `ip_set`, `ip_set_hash_ip`, `ip_set_hash_net`, `xt_set`, `sch_netem` and `sch_tbf` on the host before the cluster is created and applies `deploy/overlays/kind/chaos-mesh`. The module load is Linux only and needs root or passwordless sudo: without either the script logs a warning and continues. Under `EXTERNAL_CLUSTER=true` it loads nothing on the host and applies `<overlay>/chaos-mesh` instead, whose DaemonSet `chaos-mesh-modules` loads the modules on the nodes, and waits up to `POD_TIMEOUT` seconds for that DaemonSet's rollout; a failed wait stops the run with `ERROR: DaemonSet chaos-mesh/chaos-mesh-modules did not roll out, ...` and the command that reads the loader's log. The overlays are described in [Infrastructure Manifests](infrastructure-manifests.md#chaos-mesh-development-opt-in) and [Lab Chaos Mesh](infrastructure-manifests.md#lab-chaos-mesh) |
| `WITH_NFS` | `false` | When `true`, deploy the NFS server in `openstack` and the `csi-driver-nfs` mounter in `kube-system` in Step 3, wait for the `nfs-server` rollout, and append `csi-driver-nfs` to the Phase 3 HelmRelease wait. In kind mode it first runs `modprobe` for `nfs` and `nfsv4`, the modules the `csi-driver-nfs` node plugin mounts with, on the host before the cluster is created and applies the `deploy/overlays/kind/nfs` overlay; the server, NFS-Ganesha, needs no module. The module load is Linux only and needs root or passwordless sudo: without either the script logs a warning and continues. A rollout failure of the server stops the run with `ERROR: the NFS server did not roll out.` and the commands that read the logs of `prepare-exports` and `nfs-server`. Under `EXTERNAL_CLUSTER=true` it loads nothing on the host and applies `<overlay>/nfs` instead, whose DaemonSet `nfs-client-modules` loads the modules on the nodes; it also waits for that DaemonSet's rollout, and a failed wait stops the run with an error naming the log to read. When the overlay ships `nfs/client-policy.yaml`, it applies that NetworkPolicy before `<overlay>/nfs`, with the node network of Step 1 in place of the placeholder `NODE_NETWORK`. The overlays are described in [Infrastructure Manifests](infrastructure-manifests.md#nfs-storage-stack-opt-in) and [Lab NFS stack](infrastructure-manifests.md#lab-nfs-stack) |
| `WITH_CEPH` | `false` | Under `EXTERNAL_CLUSTER=true` only: deploy the lab Ceph. Step 3 applies `<overlay>/ceph` (the Rook operator), Phase 3 waits for the HelmRelease `rook-ceph`, Step 5 waits for the Rook CRDs and applies `<overlay>/ceph/cluster` (the CephCluster, its pools and clients, the toolbox and the key hand-off), and after Step 8 the script waits for the Ceph (`CEPH_TIMEOUT`) and syncs the two client keys into `openstack` through OpenBao. Preflight refuses the flag in kind mode, and under `EXTERNAL_CLUSTER=true` for an overlay without both kustomizations. `make teardown-infra` removes the Ceph at the end of its step 2. The overlays are described in [Lab Ceph](infrastructure-manifests.md#lab-ceph) |
| `WITH_DIZZY` | `false` | When `true`, stage dizzy's three Grafana dashboards into `deploy/bases/dizzy/dashboards/` with `hack/dizzy.sh stage-dashboards`, deploy the dizzy metrics stack (VictoriaMetrics and Grafana) in Step 3, append `dizzy-victoria-metrics` and `dizzy-grafana` to the Phase 3 HelmRelease wait, and log the Grafana URL `https://dizzy.127-0-0-1.nip.io` on the public port. A dashboard download that fails stops the run before the stack is applied. In kind mode it applies `deploy/overlays/kind/dizzy`, whose VictoriaMetrics keeps its metrics in an emptyDir and takes dizzy's OTLP export on NodePort 30428, which `hack/kind-config.yaml` maps to host port 8428; the script warns when the cluster predates that mapping. Under `EXTERNAL_CLUSTER=true` it applies `<overlay>/dizzy` instead, whose VictoriaMetrics keeps its metrics on a 10Gi claim on the cluster's default class behind a ClusterIP Service, calls no `docker port`, and the completion banner names the `kubectl port-forward` to VictoriaMetrics on local port 8428 through which `EXTERNAL_CLUSTER=true make dizzy-keystone` exports, beside Grafana on the Gateway port-forward. The overlays are described in [Infrastructure Manifests](infrastructure-manifests.md#dizzy-load-chaos-stack-development-opt-in) and [Lab dizzy stack](infrastructure-manifests.md#lab-dizzy-stack) |
| `WITH_PROMETHEUS` | `false` | When `true`, stage the Keystone Operator dashboard into `deploy/bases/prometheus/keystone-operator.json`, deploy kube-prometheus-stack (the Prometheus Operator, Prometheus and Grafana) in `monitoring` in Step 3, append `kube-prometheus-stack` to the Phase 3 HelmRelease wait and raise that wait to at least 1200 seconds, and then set `monitoring.serviceMonitor.enabled=true` on the nine service-operator HelmReleases, waiting for each one that is not suspended. In kind mode it applies `deploy/overlays/kind/prometheus-managed`, which leaves Namespace ownership to the base and whose Prometheus keeps 6 hours of metrics in an emptyDir. Under `EXTERNAL_CLUSTER=true` it applies `<overlay>/prometheus` instead, and preflight refuses the flag for an overlay without `prometheus/kustomization.yaml`. The lab's overlay leaves the Namespace `monitoring` to the base, turns off the scrape jobs of etcd, the scheduler, the controller manager and kube-proxy, keeps 7 days on a 10Gi claim on the cluster's default class, loads every PrometheusRule, and adds the dashboard of openstack-hypervisor-operator. `make teardown-infra` deletes the release, the PVCs in `monitoring` and the Service and Endpoints `kube-system/kube-prometheus-stack-kubelet` in its step 3. The overlays are described in [Infrastructure Manifests](infrastructure-manifests.md#kube-prometheus-stack-development-opt-in) and [Lab Prometheus stack](infrastructure-manifests.md#lab-prometheus-stack) |
| `WITH_MESSAGING` | `false` | When `true`, apply the `deploy/overlays/kind/messaging` overlay after Step 5 and wait for `rabbitmqcluster/shared-rabbitmq` in `openstack` to report `AllReplicasReady`. A timeout stops the run and prints the `kubectl describe` output for the broker plus the events of its server pod. The overlay is described in [Infrastructure Manifests](infrastructure-manifests.md#message-bus-development-opt-in). The `e2e-controlplane` job also uses the broker after the Cinder E2E job: the full-ControlPlane suite creates its own vhost through `tests/e2e/cinder/broker-vhost.sh` and passes that vhost's transport URL to the ControlPlane |
| `WITH_REGISTRY_CACHE` | `false` | Local-dev only. When `true`, bring up one distribution-registry (`registry:2`) pull-through proxy per upstream registry (`docker.io`, `ghcr.io`, `registry.k8s.io`, `quay.io`, plus the vanity front `oci.external-secrets.io`) on the `kind` Docker network and wire every node's containerd at them via a `certs.d/<host>/hosts.toml` mirror, so unmodified image refs are served from a persistent local cache that remains after `kind delete`. The proxy streams and caches inline (fast even on a cold pull). The containerd mirror patch is injected only into the deploy-time kind config, never the checked-in `hack/kind-config.yaml`, so CI is unaffected. Requires `yq`. See the [Extended Quick Start](../../quick-start-extended.md) |
| `PURGE_REGISTRY_CACHE` | `false` | Consumed by `make teardown-infra`. When `true`, also remove the registry pull-through cache containers and their volumes (identified by the `cobaltcore.registry-cache=true` label). The default leaves them running so the warm cache is reused on the next deploy |
| `EXTERNAL_CLUSTER` | `false` | When `true`, deploy onto the cluster the current kubeconfig context points at (the script never switches contexts) with the `EXTERNAL_OVERLAY` overlays in Steps 3 and 5. Docker and kind are not required. Preflight refuses the five kind-bound opt-ins `WITH_VPA`, `WITH_METRICS_SERVER`, `WITH_REGISTRY_CACHE`, `WITH_OVN_KERNEL_MODULES` and `WITH_FRR_K8S`; the messages for `WITH_VPA` and `WITH_METRICS_SERVER` name the opt-in fields under `spec.sizing` of the ControlPlane, since the platform already runs a VPA and serves the metrics API, and the message for `WITH_FRR_K8S` names the host FRR a metal-stack machine runs, which carries the fabric VRF instead. Preflight accepts `WITH_NFS=true` only when `<overlay>/nfs/kustomization.yaml` exists, `WITH_CHAOS_MESH=true` only when `<overlay>/chaos-mesh/kustomization.yaml` exists, `WITH_DIZZY=true` only when `<overlay>/dizzy/kustomization.yaml` exists, `WITH_PROMETHEUS=true` only when `<overlay>/prometheus/kustomization.yaml` exists and `WITH_CEPH=true`, which the kind mode refuses, only when both `<overlay>/ceph/kustomization.yaml` and `<overlay>/ceph/cluster/kustomization.yaml` exist, requires the context's API server to answer, and logs the context and the server URL. Step 1 creates no cluster; it checks for a default StorageClass, for the absence of a `node-local-dns` DaemonSet in `kube-system` and for a Ready node, and logs the class and the node names. Under `WITH_NFS=true` it also refuses a `CSIDriver/nfs.csi.k8s.io` whose `helm.toolkit.fluxcd.io` labels do not name the HelmRelease `kube-system/csi-driver-nfs`: the cluster then runs its own NFS CSI driver, which Step 3 would replace and the HelmRelease would adopt. For an overlay with `nfs/client-policy.yaml` it then reads the node network from `data.nodeNetwork` of the ConfigMap `kube-system/shoot-info`, logs it, and refuses a cluster where that value is missing or no IPv4 CIDR, or where a node has no IPv4 `InternalIP` inside it. Without `WITH_NFS=true`, when the ControlPlane of the overlay's `controlplane/` (see `EXTERNAL_OVERLAY`) has a Cinder backend on NFS, it refuses a cluster whose `CSIDriver/nfs.csi.k8s.io` is missing or does not list the `Ephemeral` lifecycle mode, and logs the driver's modes: the Cinder pods mount every export as an inline volume of that driver, and only `WITH_NFS=true` installs it. The nofile cap and the Keystone image preload are skipped. The Gateway is published as `EXTERNAL_LOADBALANCER` and `PUBLIC_SOURCE_RANGES` say; Step 5 issues its certificate from `<overlay>/infrastructure/gateway-certificate.yaml` for the suffix of its hostnames, the completion banner prints the Keystone and Horizon URLs and the command that saves the lab CA, and the bundled ControlPlane CR of `WITH_CONTROLPLANE_CR=true` gets its hostnames on that suffix. Also consumed by `make teardown-infra`. Any other value keeps the kind mode |
| `EXTERNAL_LOADBALANCER` | `true` | Read under `EXTERNAL_CLUSTER=true` only. When `true`, the overlay's EnvoyProxy `envoy-public` keeps the Gateway's proxy Service of type `LoadBalancer`, and Step 5 waits up to `POD_TIMEOUT` seconds for the address the cluster's load balancer gives it; without one it exits 1 and names this variable. The Gateway's hostnames are then `<service>.<a-b-c-d>.nip.io` for that address, on port 443, and its certificate is issued for `*.<a-b-c-d>.nip.io`, first for `127-0-0-1.nip.io` while the address is not there yet. Any other value makes the Service a `ClusterIP` Service without `externalTrafficPolicy`, keeps the hostnames on `127-0-0-1.nip.io`, and the completion banner prints a port-forward on local port 443, which takes root. That value needs mikefarah/yq v4.40.1 or newer on `PATH`. See [Public Gateway](infrastructure-manifests.md#public-gateway) |
| `PUBLIC_SOURCE_RANGES` | empty | Read under `EXTERNAL_CLUSTER=true EXTERNAL_LOADBALANCER=true` only, refused anywhere else. IPv4 CIDRs, separated by commas or blanks, which Step 5 writes as the `loadBalancerSourceRanges` of the EnvoyProxy `envoy-public`; preflight refuses an entry that is no IPv4 CIDR and needs mikefarah/yq v4.40.1 or newer on `PATH`. Step 1 adds the pod and node networks of the ConfigMap `kube-system/shoot-info`, because kube-proxy checks the ranges for the cluster's own pods as well, and refuses a cluster without it. Empty admits every source, and the completion banner warns of it |
| `EXTERNAL_OVERLAY` | `deploy/overlays/metal-stack` | Overlay root of `EXTERNAL_CLUSTER=true`: its `base/` and `infrastructure/` replace `deploy/overlays/kind/base` and `deploy/overlays/kind/infrastructure`. Relative to the repository root unless absolute. Preflight fails when either kustomization is missing, or `infrastructure/gateway-certificate.yaml`, the template of the Gateway's Certificate whose placeholder `PUBLIC_SUFFIX` Step 5 replaces; the overlay's `infrastructure/` has to render the EnvoyProxy `envoy-public` in `envoy-gateway-system` as well. An overlay may also carry a `controlplane/` kustomization, which `make deploy-infra` names in its `WITH_CONTROLPLANE=true` completion hint and never applies; while it exists and `WITH_CONTROLPLANE_CR` is not `true`, preflight renders it and refuses a failing render, a render with no ControlPlane or more than one, a ControlPlane other than `openstack/<CONTROLPLANE_NAME>`, the only one Step 7 seeds, and, unless `WITH_NFS=true`, a ControlPlane with a Cinder backend on the in-cluster NFS server `nfs-server.openstack`, which only `WITH_NFS=true` deploys. The server counts under `nfs-server.openstack`, `nfs-server.openstack.svc` and `nfs-server.openstack.svc.cluster.local`, in any case and the last with a trailing dot too. A backend on any other NFS server passes preflight, and Step 1 checks the cluster for the CSI driver it mounts through (see `EXTERNAL_CLUSTER`). Unless `WITH_CEPH=true`, preflight also refuses a ControlPlane with a Cinder volume backend or backup target on a monitor of the lab Ceph, which only `WITH_CEPH=true` deploys: a monitor `rook-ceph-mon-<letter>` in the namespace `rook-ceph`, under `.rook-ceph`, `.rook-ceph.svc` or `.rook-ceph.svc.cluster.local`, in any case and the last with a trailing dot too. An entry on any other Ceph passes. The lab's own `controlplane/` puts both entries on the lab Ceph, so it needs `WITH_CEPH=true`. A `hypervisor/` kustomization, with `hypervisor-fixtures/` beside it, is applied by hand as well; `make teardown-infra` removes both in its step 0. An optional `nfs/` kustomization is what Step 3 applies under `WITH_NFS=true` in place of `deploy/overlays/kind/nfs`; it has to render the Deployment `nfs-server` and the DaemonSet `nfs-client-modules` in `openstack` and the HelmRelease `csi-driver-nfs` in `kube-system`, the three objects the script waits for, and `make teardown-infra` removes it at the end of its step 2. `nfs/` may also ship `client-policy.yaml`, a NetworkPolicy template outside the kustomization whose placeholder `NODE_NETWORK` the script replaces with the node network of a Gardener shoot; an overlay for a cluster without the ConfigMap `kube-system/shoot-info` ships none. An optional `chaos-mesh/` kustomization is what Step 3 applies under `WITH_CHAOS_MESH=true` in place of `deploy/overlays/kind/chaos-mesh`; it has to render the DaemonSet `chaos-mesh-modules` and the HelmRelease `chaos-mesh` in `chaos-mesh`, the two objects the script waits for, and `make teardown-infra` removes it before its step 0. An optional `dizzy/` kustomization is what Step 3 applies under `WITH_DIZZY=true` in place of `deploy/overlays/kind/dizzy`; it has to render the HelmReleases `dizzy-victoria-metrics` and `dizzy-grafana` in `dizzy`, the two objects the script waits for and `make teardown-infra` deletes in its step 3, and it takes its dashboards from `deploy/bases/dizzy/dashboards/`, which Step 3 stages. An optional `prometheus/` kustomization is what Step 3 applies under `WITH_PROMETHEUS=true` in place of `deploy/overlays/kind/prometheus-managed`; it has to render the HelmRelease `kube-prometheus-stack` in `monitoring`, the object the script waits for and `make teardown-infra` deletes in its step 3, and it takes the Keystone dashboard from `deploy/bases/prometheus/keystone-operator.json`, which Step 3 stages. Optional `ceph/` and `ceph/cluster/` kustomizations are what Steps 3 and 5 apply under `WITH_CEPH=true`, with no kind counterpart; `ceph/` has to render the HelmRelease `rook-ceph` in `rook-ceph`, the object Phase 3 waits for, and `ceph/cluster/` the CephCluster `rook-ceph` with its device set first, the SecretStore `openbao-ceph-store` in `rook-ceph` and in `openstack`, the PushSecrets `ceph-client-cinder` and `ceph-client-cinder-backup` in `rook-ceph` and the ExternalSecrets of the same names in `openstack`, the objects the script waits for. `make teardown-infra` removes both at the end of its step 2. Read by `make deploy-infra` and `make teardown-infra` |
| `TEARDOWN_TIMEOUT` | `600` | Consumed by `make teardown-infra` under `EXTERNAL_CLUSTER=true`: seconds each delete waits for its objects to be gone before the teardown exits 1 |
| `TEARDOWN_POLL_SECONDS` | `5` | Consumed by `make teardown-infra` under `EXTERNAL_CLUSTER=true`: seconds between two reads of the three waits that poll, for the stack CRs still being reaped, the pods and PersistentVolumes on an `nfs.csi.k8s.io` volume, and the Rook cleanup Jobs |

**Example: override HelmRelease timeout:**

```bash
HELMRELEASE_TIMEOUT=600 make deploy-infra
```

## CI Job

The `e2e-infra` job of `.github/workflows/ci.yaml` calls
`.github/workflows/ci-e2e-infra.yaml`, which holds the steps below. It runs
only on pull requests (`github.event_name == 'pull_request'`) and only when the
`e2e-infra` path filter of the `changes` job matches. Its only dependency is `changes`, so it starts
after that job resolves the path filters.

**Job steps:**

1. Checkout repository (SHA-pinned `actions/checkout`)
2. Setup Go (SHA-pinned `actions/setup-go` with `go-version-file: go.work`)
3. Create kind cluster (`create-kind-cluster` composite action with `hack/kind-config.yaml`)
4. Setup E2E infrastructure (`setup-e2e-infra` composite action): install Flux
   CLI v2.9.6 for diagnostics and the pinned test dependencies, then run
   `make deploy-infra` with `SKIP_KIND_CREATE=true`
5. Run Chainsaw E2E tests against `tests/e2e/infrastructure/`
6. Re-run `make deploy-infra` with unchanged parameters and without
   `SKIP_KIND_CREATE`, exercising the script's existing-cluster detection
7. Re-run the full infrastructure suite with report
   `chainsaw-report-rerun`
8. Re-run `make deploy-infra` with `WITH_METRICS_SERVER=true` and
   `WITH_NFS=true`. Phase 3 waits for both HelmReleases to become Ready, and
   Step 3 waits for `Deployment/nfs-server` to roll out. Both opt-ins share one
   convergence run; a separate NFS-only run would repeat the base install just
   to apply `deploy/overlays/kind/nfs` and add one release to the wait list.
9. Assert the NFS opt-in with `kubectl get deployment nfs-server -n openstack`
   and `kubectl get helmrelease csi-driver-nfs -n kube-system`. The
   `nfs-health` suite skips when the server is absent, so these checks make a
   missing `WITH_NFS=true` fail the job instead of leaving the stack untested.
10. Run a scoped Chainsaw suite with report `chainsaw-report-additive` over
    infra-stack-health, garage-health, flux-web-health, no-prometheus-when-disabled,
    openbao-instance, and nfs-health. This excludes the metrics-server and NFS
    absence suites, which would fail after enabling those components.
11. Dump diagnostic info on failure (`kubectl get`, `flux logs`)
12. Upload the JUnit report as a workflow artifact with
    SHA-pinned `actions/upload-artifact` and `if: always()`
13. Delete the kind cluster with `hack/ci-delete-kind-cluster.sh` and
    `if: always()`. This runs last so step 11 can inspect the cluster after a
    failure. A cluster left behind produces a warning; cleanup does not fail
    the job.

**Configuration:**

| Setting | Value |
| --- | --- |
| `timeout-minutes` | 50 |
| `permissions` | `contents: read` (declared by `ci-e2e-infra.yaml`) |
| `concurrency` | Cancel-in-progress on PRs (inherited from workflow-level) |
| Action pinning | All `uses:` references are SHA-pinned with version comments |

## Chainsaw E2E Test

**File:** `tests/e2e/infrastructure/infra-stack-health/chainsaw-test.yaml`

The test checks core infrastructure readiness and Flux bootstrap resources:

| # | Assertion | Namespace | Resource |
| --- | --- | --- | --- |
| 1 | cert-manager Deployment ready | `cert-manager` | `Deployment` |
| 2 | OpenBao StatefulSet ready | `shared-services` | `StatefulSet` |
| 3 | ESO Deployment ready | `external-secrets` | `Deployment` |
| 4 | MariaDB Operator Deployment ready | `mariadb-system` | `Deployment` |
| 5 | Memcached Operator Deployment ready | `memcached-system` | `Deployment` |
| 6 | ClusterIssuer Ready condition | (cluster-scoped) | `ClusterIssuer` |
| 7 | MariaDB CR Ready condition | `openstack` | `MariaDB` |
| 8 | Memcached CR Ready condition | `openstack` | `Memcached` |
| 9 | ClusterSecretStore Valid condition | (cluster-scoped) | `ClusterSecretStore` |
| 10 | ExternalSecrets SecretSynced | `openstack` | `ExternalSecret` (x3) |
| 11 | FluxInstance `Ready` condition | `flux-system` | `FluxInstance` |
| 12 | FluxReport with a non-empty distribution entitlement | `flux-system` | `FluxReport` |
| 13 | Flux operator and four toolkit controller Deployments available | `flux-system` | `Deployment` (x5) |

Assert timeout is ~5 minutes to account for operator startup time.

The `e2e-infra` job auto-discovers every `chainsaw-test.yaml` under
`tests/e2e/infrastructure/`, so sibling suites join the job without separate
workflow entries.

**File:** `tests/e2e/infrastructure/garage-health/chainsaw-test.yaml`

Covers the Garage object store (the S3 backend for the Glance e2e suites):

| # | Assertion | Namespace | Resource |
| --- | --- | --- | --- |
| 1 | garage-operator Deployment ready + HelmRelease Ready | `garage-system` | `Deployment`, `HelmRelease` |
| 2 | Credential ExternalSecrets SecretSynced: `garage-admin-token` and `garage-s3-credentials` beside the CRs, plus the retained `garage-s3-credentials` copy the Glance consumers read | `shared-services`, `openstack` | `ExternalSecret` (x3) |
| 3 | GarageCluster `Running`; GarageBucket / GarageKey `Ready` | `shared-services` | `GarageCluster`, `GarageBucket`, `GarageKey` |
| 4 | The two S3 credential Secret copies match; then put + list with the imported key over path-style HTTP. The probe pod stays in `openstack` and reaches Garage through `garage.shared-services.svc.cluster.local` | `openstack` | `script` (throwaway `aws-cli` pod) |

**File:** `tests/e2e/infrastructure/nfs-health/chainsaw-test.yaml`

Covers the NFS stack behind `WITH_NFS`, from the kind overlay or from the
metal-stack lab's `nfs/` (see
[Lab NFS stack](infrastructure-manifests.md#lab-nfs-stack)); against the lab it
runs by hand. It skips with a `SKIP:` line when `Deployment/nfs-server` is
absent, so the default CI runs pass, and it runs
as one `script` step because chainsaw has no step-level skip:

| # | Assertion | Namespace | Resource |
| --- | --- | --- | --- |
| 1 | Presence gate on `Deployment/nfs-server` (`--ignore-not-found`, so only a genuine absence skips and a failed lookup fails), then leftover `Namespace/nfs-health-probe` and the two `nfs-health-*` PersistentVolumes deleted up front | `openstack`, (cluster-scoped) | `Deployment`, `Namespace`, `PersistentVolume` |
| 2 | `nfs-server` rolled out, its container log holds `Root fs for export /exports is /exports` (otherwise the suite prints the log's `FSAL` lines), and its EndpointSlices carry at least one address | `openstack` | `Deployment`, `EndpointSlice` |
| 3 | `HelmRelease/csi-driver-nfs` Ready, `DaemonSet/csi-nfs-node` with `numberReady >= 1`, `CSIDriver/nfs.csi.k8s.io` present | `kube-system`, (cluster-scoped) | `HelmRelease`, `DaemonSet`, `CSIDriver` |
| 4 | Two static PV/PVC pairs (`nfs.csi.k8s.io`, `nfsvers=4.1,soft,timeo=30,retrans=2`) bound at the os-brick mount points `/var/lib/cinder/mnt/<md5(share)>` and `/var/lib/cinder/backup_mount/<md5(share)>`, the md5 taken over the share string with no trailing newline | `nfs-health-probe` | `PersistentVolume`, `PersistentVolumeClaim` |
| 5 | A `restricted`-admitted probe pod (UID 42424, no `fsGroup`) finds both mounts in `/proc/mounts`, writes and reads back `nfs-health.probe` under each, and `stat` reports `42424 42424 660` twice; the pod phase must be `Succeeded` and the log capture non-empty | `nfs-health-probe` | `Pod` (throwaway, the pinned server image) |
| 6 | `finally` deletes the Pod, then the Namespace, then both PersistentVolumes (`--ignore-not-found --wait=false`), on the passing path too | `nfs-health-probe`, (cluster-scoped) | `Pod`, `Namespace`, `PersistentVolume` |

**File:** `tests/e2e/infrastructure/no-nfs-when-disabled/chainsaw-test.yaml`

Pins the default posture: a cluster deployed without `WITH_NFS` carries none of
the four resources. It mirrors `no-metrics-server-when-disabled`, and the
additive `WITH_NFS=true` CI run excludes it because this suite would then
rightly fail. Every lookup runs through one helper that separates a genuine
absence (`--ignore-not-found`, or a missing CRD on a bare kind cluster) from a
failed lookup, so a transient API error stops the suite instead of passing as
absence:

| # | Assertion | Namespace | Resource |
| --- | --- | --- | --- |
| 1 | No `HelmRepository/csi-driver-nfs` | `flux-system` | `HelmRepository` |
| 2 | No `HelmRelease` named `csi-driver-nfs` in any namespace, from a `--field-selector` list | (all) | `HelmRelease` |
| 3 | No `Deployment/nfs-server` | `openstack` | `Deployment` |
| 4 | No `CSIDriver/nfs.csi.k8s.io` | (cluster-scoped) | `CSIDriver` |

**File:** `tests/e2e/infrastructure/no-frr-k8s-when-disabled/chainsaw-test.yaml`

Pins the default posture of the frr-k8s opt-in: a cluster deployed without
`WITH_FRR_K8S=true` carries none of the four. The `e2e-infra` job threads the
flag as an empty string, so the suite also covers the empty value. It uses the
lookup helper of `no-nfs-when-disabled`:

| # | Assertion | Namespace | Resource |
| --- | --- | --- | --- |
| 1 | No `Namespace/frr-k8s-system` | (cluster-scoped) | `Namespace` |
| 2 | No CRD of the group `frrk8s.metallb.io` | (cluster-scoped) | `CustomResourceDefinition` |
| 3 | No `HelmRelease` named `frr-k8s` in any namespace, from a `--field-selector` list | (all) | `HelmRelease` |
| 4 | No `HelmRepository/frr-k8s` | `flux-system` | `HelmRepository` |

**File:** `tests/e2e/infrastructure/openbao-instance/chainsaw-test.yaml`

Covers the openbao-operator and the proving `OpenBaoCluster` instance:

| # | Assertion | Namespace | Resource |
| --- | --- | --- | --- |
| 1 | openbao-operator Deployment ready + HelmRelease Ready | `openbao-operator-system` | `Deployment`, `HelmRelease` |
| 2 | The quota and LimitRange the provisioner wrote for the tenant `openstack` carry its figures, with no `limits.*` key and no default limit | `openstack` | `script` (`ResourceQuota`, `LimitRange`, `OpenBaoTenant`) |
| 3 | Unseal-key ExternalSecret SecretSynced, and the instance's `ownerReference` adoption of the Secret it materialized | `openstack` | `ExternalSecret`, `Secret`, `OpenBaoCluster` |
| 4 | OpenBaoCluster `Available` with `readyReplicas: 1`, `APIServerNetworkReady`, and a non-empty `spec.network.apiServerEndpointIPs` | `openstack` | `OpenBaoCluster` |
| 5 | Kubernetes auth to AppRole to KV v2 round-trip, including a rejected login with a wrong secret ID | `openstack` | `script` (`kubectl exec` into the instance pod) |
| 6 | Pod deletion, then the replacement pod reports `sealed: false` without any unseal command | `openstack` | `script` (`kubectl exec` into the instance pod) |

## Pinned Tool Versions

`hack/install-test-deps.sh` installs these pinned versions with SHA256 checksum
verification. For flux, kind, and kubectl, SHA256 hashes are pinned as constants
in the script (per-platform). For chainsaw, checksums are fetched from upstream
until pinned hashes are available. To update hashes after a version bump,
download the new release artifacts, compute SHA256 with `sha256sum` or
`shasum -a 256` on macOS, and replace the values in the script.

| Tool | Version | SHA256 Pinning |
| --- | --- | --- |
| chainsaw | v0.2.15 | upstream (fetched) |
| flux | 2.9.5 | pinned |
| kind | v0.33.0 | pinned |
| kubectl | v1.37.0 | pinned |

Flux is optional in `hack/install-test-deps.sh` and installs at v2.9.5 when
`WITH_FLUX_CLI=true`. The CI composite action installs v2.9.6 separately for
`flux logs`.

## Quick Start

```bash
# Install prerequisites (installs to ~/.local/bin — ensure it is in PATH)
make install-test-deps
export PATH="${HOME}/.local/bin:${PATH}"

# Deploy infrastructure stack
make deploy-infra

# Run E2E tests
make e2e

# Clean up
make teardown-infra
```

## Related Resources

- [OpenBao Bootstrap Procedure](openbao-bootstrap.md) — OpenBao deployment and bootstrap
- `deploy/bases/operators/` — Production FluxCD base manifests
- `deploy/overlays/kind/` — Kind-specific kustomize overlays
- `tests/e2e/infrastructure/` — Chainsaw E2E test files
- `.github/workflows/ci.yaml` — CI workflow with `e2e-infra` job
