---
title: Quick Start (Extended)
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Quick Start (Extended): Keystone Operator on Kind

> Looking for the shortest happy-path on macOS with port `8443`?
> See the compact [Quick Start](./quick-start.md). This page is the
> deep-dive variant with UI tours, fallbacks, the local-build path,
> the production HelmRelease, E2E and Tempest.

This guide walks through running the Keystone operator on a local [kind](https://kind.sigs.k8s.io/)
cluster. It follows the same steps used by the E2E test suite, so the cluster you end up with is
identical to what CI validates.

**What you get after completing this guide:**

- A single-node kind cluster with the full infrastructure stack (cert-manager, MariaDB operator,
  Memcached operator, External Secrets Operator, OpenBao)
- The Keystone operator running with leader election
- A `Keystone` custom resource that provisions a Keystone API service backed by MariaDB and Memcached

On the map of the five quick starts this page is the box Quick Start (Extended): the devstack
of the [Quick Start](./quick-start.md), with every step explained. Step 2 creates the kind
cluster `cobaltcore` on host port 443. The Quick Start creates a cluster of the same name on
8443, so run `make teardown-infra` first if that cluster still runs.

![A map of the five quick starts. Two of them run one standalone Keystone on a kind cluster on the workstation. The Quick Start deploys the infrastructure stack, the keystone-operator and one Keystone resource, and ends with an authenticated token. The Quick Start (Extended) is the same devstack in more depth, with the UIs, the opt-ins, local builds, the E2E suite and Tempest, and going there from the Quick Start needs make teardown-infra first, because its Step 2 creates the same cobaltcore cluster on port 443. The other three run a whole control plane from one ControlPlane resource. The Quick Start (ControlPlane) runs on a fresh kind cluster and ends with a token, an image, a secret, a network and the Horizon dashboard. The Quick Start (metal-stack) runs the same ControlPlane resource on a Gardener shoot on metal-stack, turns every worker into a KVM hypervisor, and ends with a server on every worker, a volume, a live migration, an eviction and a backup. The Quick Start (Orders) extends the ControlPlane devstack without a teardown: a second kind cluster joins it as a registered target, a service owner orders seven pieces from an assigned namespace on each cluster, and it ends with four Secrets on the target and four Jobs that use them. Going from a standalone Keystone to a ControlPlane is a mode change that needs make teardown-infra and a fresh cluster. Four of them begin at git clone; the Quick Start (Orders) begins on the ControlPlane devstack.](./diagrams/quickstart-map.svg)

---

## Prerequisites

### System requirements

| Resource | Minimum |
|----------|---------|
| RAM | 8 GB available to the container runtime |
| CPU | 2 cores |
| Disk | 10 GB free |

### Required and optional tools

| Tool | Install |
|------|---------|
| Container runtime | [Docker](https://docs.docker.com/get-docker/) or [Podman](https://podman.io/docs/installation) |
| [Git](https://git-scm.com/downloads) | required to clone the repository |
| [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation) | see below |
| [kubectl](https://kubernetes.io/docs/tasks/tools/) | see below |
| [Helm](https://helm.sh/docs/intro/install/) | platform installer |
| [jq](https://jqlang.org/download/) | platform installer |
| [curl](https://curl.se/download.html) | required for the API and Prometheus checks |
| Chainsaw | installed by `make install-test-deps`; needed for the E2E section |
| [python-openstackclient](https://docs.openstack.org/python-openstackclient/latest/) | required for the external `openstack token issue` check |
| [OpenSSL](https://docs.openssl.org/) CLI | required for the optional OpenBao client-certificate setup in Step 4b |

**Optional:** [Flux CLI](https://fluxcd.io/flux/installation/) for ad-hoc debugging only. `make deploy-infra` bootstraps Flux via flux-operator + `FluxInstance` and does not require the CLI.

Use Docker Desktop on macOS. On Linux, use rootful Docker or Podman if you
prefer; the host-port override path documents the privileged-port tradeoffs for
those runtimes below.

You need `make` for the install and deployment targets below. The `KIND_HOST_PORT`
override path also needs [`yq`](https://github.com/mikefarah/yq) v4.40.1 or
newer on `PATH`.

::: tip Nix users
Nix users can run `nix develop` instead of `make install-test-deps` to enter the
repository's pinned development environment. It also provides `controller-gen`,
`gofumpt`, `golangci-lint`, `kustomize`, `chainsaw`, and the envtest assets. See
[Nix Development Environment](./contributing/nix-dev-environment.md). Docker
still has to be installed separately because kind needs a running daemon.
:::

---

## Step 1: Clone the repository

```bash
git clone https://github.com/c5c3/cobaltcore.git
cd cobaltcore
```

For Podman, ensure the Podman machine is already running and make kind use the
same provider:

```bash
export KIND_EXPERIMENTAL_PROVIDER=podman
```

The project ships a helper script that downloads and verifies kind and kubectl with pinned
SHA256 checksums. The authoritative versions are declared at the top of
`hack/install-test-deps.sh`. Use that script to keep your versions in sync with CI:

```bash
make install-test-deps
```

To also install the optional Flux CLI (for diagnostics only), opt in explicitly:

```bash
WITH_FLUX_CLI=true make install-test-deps
```

By default, binaries are installed to `~/.local/bin`. Make sure that directory is in your `PATH`:

```bash
export PATH="${HOME}/.local/bin:${PATH}"
```

---

## Step 2: Create the kind cluster

The project provides a `hack/kind-config.yaml` with a single control-plane node configuration:

```bash
kind create cluster \
  --name cobaltcore \
  --config hack/kind-config.yaml \
  --wait 60s
```

Verify the cluster is ready:

```bash
kubectl cluster-info --context kind-cobaltcore
```

::: warning Host port 443 binding requirement
The kind config binds host TCP port `443` (mapped to NodePort `31443`) so the
[Quick Start endpoint](#access-keystone-from-your-local-machine)
`https://keystone.127-0-0-1.nip.io/v3` resolves directly from your workstation.
Binding a port below 1024 is privileged on every host OS, and the failure mode
differs by platform.

**Linux** requires `CAP_NET_BIND_SERVICE`, granted by default with **rootful
Docker**. With **rootless Docker** or **Podman**, or when the host sets
`net.ipv4.ip_unprivileged_port_start` to `443` or higher, `kind create
cluster` fails with `failed to start container … bind: permission denied`
on port 443.

**macOS** Docker Desktop binds privileged ports through a system helper
(`vmnetd`) at `/var/run/com.docker.vmnetd.sock`. When that socket is missing,
`kind create cluster` fails with
`connecting to /var/run/com.docker.vmnetd.sock: dial unix … no such file or
directory`. It is commonly missing after a user-mode install of Docker Desktop,
or when you are using Colima / OrbStack / Rancher Desktop. Fix it by enabling
**Docker Desktop → Settings → Advanced →
"Allow privileged port mapping"** (Docker prompts for an admin password and
installs the helper), or run
`sudo /Applications/Docker.app/Contents/MacOS/install vmnetd` and restart
Docker Desktop. Other Docker runtimes do not ship `vmnetd`. Use the override
below instead.

**Override the host port without privileged binding (any OS):** skip the
manual cluster creation and `kubectl cluster-info` commands above. Leave the
cluster absent, then export `KIND_HOST_PORT` before Step 3. `make deploy-infra`
creates the cluster with a non-privileged kind config; the script only renders
that config when it creates a fresh cluster. If the cluster already exists,
run `make teardown-infra` first; this deletes the kind cluster and its
workloads. The Envoy proxy still listens on NodePort `31443` inside the cluster;
only the host-side bind moves.

```bash
export KIND_HOST_PORT=8443
```

The `KIND_HOST_PORT` override needs `yq` on PATH (only required when the value
differs from `443`). The `gateway-quick-start-smoke` Chainsaw suite curls the
default `https://keystone.127-0-0-1.nip.io/v3` URL on port 443, so use a
default-port cluster when running that suite. The
[`kubectl port-forward` fallback](#fallback-kubectl-port-forward) is for
manual API checks; it does not change the suite's URL.

The same kind config also binds host loopback port `8428` (mapped to NodePort
`30428`) unconditionally, so you can enable the opt-in dizzy load/chaos stack
(`WITH_DIZZY=true`) later without recreating the cluster. Port
`8428` must therefore be free even for a plain `make deploy-infra`. If another
process already holds it, `kind create cluster` fails with
`port is already allocated`; a local VictoriaMetrics binds `8428` by default.
Free the port (or stop that process) before creating the cluster.
:::

---

## Step 3: Deploy the infrastructure stack {#step-3-deploy-the-infrastructure-stack}

The `deploy-infra` target runs an 8-step deployment sequence that installs and configures all
dependencies the Keystone operator needs:

```bash
make deploy-infra
```

The figure shows the run with its waits and with the step each opt-in changes.
[Deployment Sequence](./reference/infrastructure/e2e-deployment.md#deployment-sequence)
describes every step of the run in full, with each wait and the variable that
bounds it.

![The run of make deploy-infra as eight numbered steps from top to bottom, with the opt-ins beside the step each one changes. Before Step 1 the script runs its preflight checks and, in kind mode, loads the kernel modules some opt-ins need. Step 1 forks: kind mode creates the cluster from hack/kind-config.yaml or keeps the one that exists, and EXTERNAL_CLUSTER=true creates none and checks the cluster of the current context. Step 2 installs the flux-operator, the Namespaces and the FluxInstance, waits for the FluxInstance to be Ready, and installs the Gateway API and Envoy Gateway CRDs. Step 3 applies the base overlay, deploy/overlays/kind/base or base/ of EXTERNAL_OVERLAY. Step 4 waits for the releases in four phases: cert-manager and its webhook, the four TLS prerequisites, the infrastructure releases, and the Kustomization rabbitmq-cluster-operator. Once the operator CRDs are registered, Step 5 applies the infrastructure overlay and waits for the Gateway openstack-gw to be Programmed. Step 6 waits for the OpenBao pods to run. Step 7 initialises, unseals and configures OpenBao and waits for its pods to be Ready. Step 8 waits for the ExternalSecrets keystone-admin, keystone-db and mariadb-root-password. After Step 8 the script waits for the proving OpenBao instance, for Garage and, without a ControlPlane, for the MariaDB openstack-db. The opt-in boxes: KIND_HOST_PORT, KIND_CONFIG, SKIP_KIND_CREATE and WITH_REGISTRY_CACHE act on the cluster creation. WITH_CHAOS_MESH, WITH_PROMETHEUS, WITH_DIZZY, WITH_NFS, WITH_CEPH, WITH_METRICS_SERVER, WITH_VPA and WITH_FRR_K8S each add an overlay in Step 3 and a release to the wait of Step 4. WITH_CEPH also applies ceph/cluster in Step 5 and, after Step 8, waits for the Ceph cluster and syncs its client keys. WITH_CONTROLPLANE resumes the service-operator releases in Step 3, leaves MariaDB, Memcached and the three ExternalSecrets out of Step 5, skips the wait of Step 8, and ends with the operator stack Ready and a dry-run of the ControlPlane admitted. WITH_MESSAGING adds a RabbitMQ broker after Step 5.](./diagrams/deploy-infra-run.svg)

The table sums the steps up. Rows 2a and 2b are the two CRD installs that end
Step 2. The Deployment Sequence linked above has the details of every step.

| Step | What happens |
|------|-------------|
| 1 | Create the kind cluster if it does not exist; otherwise keep the existing cluster. With `EXTERNAL_CLUSTER=true`, check the current context instead. |
| 2 | **Install flux-operator** and apply `FluxInstance/flux`, then wait until the instance is `Ready`. |
| 2a | **Install the Gateway API CRDs** of `GATEWAY_API_VERSION`. The keystone-operator watches `HTTPRoute`. |
| 2b | **Install the Envoy Gateway CRDs** of `ENVOY_GATEWAY_VERSION`. The `envoy-gateway` release and `Gateway/openstack-gw` follow in Step 3, and Keystone attaches its HTTPRoute in Step 7 of this page. |
| 3 | Apply the base overlay `deploy/overlays/kind/base`: namespaces, sources, releases and the Gateway. |
| 4 | Wait for the releases in four phases, cert-manager first and the `rabbitmq-cluster-operator` Kustomization last. |
| 5 | Apply the infrastructure overlay `deploy/overlays/kind/infrastructure` and wait until `Gateway/openstack-gw` is `Programmed`. |
| 6 | Wait for the OpenBao pod to reach the phase `Running`. |
| 7 | **Bootstrap OpenBao**: initialise, unseal, configure, and seed the bootstrap secrets. |
| 8 | Wait for the ExternalSecrets `keystone-admin`, `keystone-db` and `mariadb-root-password` to sync. |

The script also triggers a re-reconciliation of the `openstack-db` MariaDB CR and waits for it to
become `Ready` before returning.

The `keystone-admin`, `keystone-db`, and `mariadb-root-password` ExternalSecrets applied
in Step 5 and awaited in Step 8 are **kind-overlay shims**
(`deploy/overlays/kind/infrastructure/`) that keep this standalone Keystone flow self-contained.
The production stack (`deploy/bases/eso-store/`) ships only the `ClusterSecretStore`: in a
ControlPlane-based deployment the admin password is projected per ControlPlane by the
c5c3-operator, and the MariaDB root password is expected from a non-kind Flux MariaDB
baseline.

Expected duration: 5 to 10 minutes on first run.

If your machine is slow, override the default timeouts with environment variables:

```bash
HELMRELEASE_TIMEOUT=900 POD_TIMEOUT=600 make deploy-infra
```
To inspect the Flux installation, query the `FluxReport/flux`, which summarizes
the state and version of each Flux controller and the entitlement status:

```bash
kubectl get fluxreport/flux -n flux-system -o yaml
```
::: details What gets deployed
`make deploy-infra` installs the following workloads. UI releases marked
`Starting` may still be reconciling:

```
flux-system           flux-operator-*                Ready (reconciles FluxInstance/flux)
flux-system           source-controller-*            Ready
flux-system           kustomize-controller-*         Ready
flux-system           helm-controller-*              Ready
flux-system           notification-controller-*      Ready
flux-system           flux-web-*                     Starting or Ready (kind-only; see Step 4a)
envoy-gateway-system  envoy-gateway-*                Ready (kind-only; provides openstack-gw; see Step 2b)
cert-manager          cert-manager-*         Ready
mariadb-system        mariadb-operator-*     Ready
memcached-system      memcached-operator-*   Ready
external-secrets      external-secrets-*     Ready
shared-services       openbao-0              Ready (unsealed; kind overlay enables the UI on :8200; see Step 4b)
openstack             openstack-db-*         Ready (MariaDB cluster)
openstack             openstack-memcached-*  Ready (Memcached cluster)
headlamp-system       headlamp-*             Starting (kind-only demo UI, not waited on)
monitoring            kube-prometheus-stack-prometheus-*   Ready (kind-only; WITH_PROMETHEUS=true; see Step 4c)
monitoring            kube-prometheus-stack-grafana-*      Ready (kind-only; WITH_PROMETHEUS=true; see Step 4c)
monitoring            kube-prometheus-stack-operator-*     Ready (kind-only; WITH_PROMETHEUS=true; see Step 4c)
kube-system           metrics-server-*                     Ready (kind-only; WITH_METRICS_SERVER=true)
kube-system           vertical-pod-autoscaler-recommender-*  Ready (kind-only; WITH_VPA=true)
frr-k8s-system        frr-k8s-statuscleaner-*              Ready (kind-only; WITH_FRR_K8S=true; DaemonSet frr-k8s idle until a node is labelled)
dizzy                 dizzy-victoria-metrics-server-*      Ready (kind-only; WITH_DIZZY=true)
dizzy                 dizzy-grafana-*                      Ready (kind-only; WITH_DIZZY=true)
```

Headlamp is deployed asynchronously and is **not** part of the `deploy-infra` wait list: a
broken upstream chart release must never block E2E runs. Step 4 below waits for it explicitly
at the point you actually need the UI.

The Flux Web UI is also installed asynchronously and is not part of that wait list. Step 4a
waits for its HelmRelease before starting the port-forward.

The OpenBao UI is served by the same `openbao` Service that backs the bootstrap scripts; the
kind overlay flips `ui = true` in the standalone Raft config, while the production
flux-system overlay keeps it disabled.

The `openstack` namespace also holds the synced secrets:

```
openstack   keystone-admin        (admin password from OpenBao)
openstack   keystone-db           (database credentials from OpenBao)
```
:::

::: tip Enabling Chaos Mesh
Chaos Mesh is **not installed by default** in the kind Quick Start. The default
`make deploy-infra` flow leaves the `chaos-mesh` namespace absent so first-run
deployments are faster and do not require the `chaos-daemon` privileged
DaemonSet on hosts that don't need it. Production overlays (`deploy/bases/operators/`)
also explicitly omit Chaos Mesh.

Opt in by setting `WITH_CHAOS_MESH=true` before `make deploy-infra`:

```bash
WITH_CHAOS_MESH=true make deploy-infra
```

This applies the kind-only overlay at `deploy/overlays/kind/chaos-mesh/`, loads the
chaos-daemon kernel modules on the kind node, and waits for the Chaos Mesh
HelmRelease to become Ready alongside the other operators. It is required
before running the chaos E2E suites;
[Chaos E2E Tests](./reference/testing/chaos-e2e-tests.md) has the full prerequisite
list and `make e2e-chaos` workflow.
:::

`make deploy-infra` is idempotent: it converges without changing a stack when
rerun with the same parameters, and it installs components added by newly
enabled `WITH_*` opt-ins.

Two caveats apply. `WITH_REGISTRY_CACHE=true` only becomes fully active on a
cluster **created** with it. On a pre-existing cluster the deploy prints a
warning that the mirrors stay inert until the cluster is recreated with the
flag. And flipping `WITH_CONTROLPLANE=true` on an already-provisioned standalone
stack is a **mode change**, not an additive opt-in: the ControlPlane provisions
its own MariaDB/Memcached. Use a fresh cluster (`make teardown-infra` first).

Removing a previously enabled flag does not uninstall that component; cleanup is
`make teardown-infra`'s job.

The kube-prometheus-stack is **not installed by default** in the kind Quick Start. The default
`make deploy-infra` flow puts no workload into the `monitoring` namespace, so
first-run deployments stay lean and do not pin extra CPU/memory on a developer laptop.
Production overlays (`deploy/bases/operators/`) also omit the stack, because production
clusters wire their own Prometheus.

Opt in by setting `WITH_PROMETHEUS=true` before `make deploy-infra`:

```bash
WITH_PROMETHEUS=true make deploy-infra
```

This applies the kind-only overlay at `deploy/overlays/kind/prometheus/`, waits for the
`kube-prometheus-stack` HelmRelease to become Ready, and patches the
keystone-operator HelmRelease to enable its `ServiceMonitor`. Use it when you
want to visualise the keystone-operator metrics live (reconcile p95,
error rate); [Step 4c: Open the Grafana UI](#step-4c-grafana-ui) has the
port-forward and the bundled `Keystone Operator` dashboard.

`metrics-server` is **not installed by default** in the kind Quick Start. The
default `make deploy-infra` flow leaves the `kube-system` metrics-server absent
so first-run deployments stay lean. Production overlays (`deploy/bases/operators/`)
also omit it, because managed distributions ship their own.

Opt in by setting `WITH_METRICS_SERVER=true` before `make deploy-infra`:

```bash
WITH_METRICS_SERVER=true make deploy-infra
```

This applies the kind-only overlay at `deploy/overlays/kind/metrics-server/` and waits
for the `metrics-server` HelmRelease to become Ready. It is the prerequisite
for the [Autoscaling (HPA) recipe](./guides/advanced-configuration.md#autoscaling-hpa):
without it the generated HorizontalPodAutoscaler reports `unknown/80%` and never
scales.

`WITH_VPA=true make deploy-infra` installs metrics-server too, together with
the VPA CRDs and the kind-only VPA recommender at `deploy/overlays/kind/vpa/`. The CI
sizing measurement reads the recommender, and the `e2e-autoscaling` job
deploys it so the operators create the VerticalPodAutoscalers a
`verticalAutoscaling` block opts into
([VPA recommender](./reference/infrastructure/infrastructure-manifests.md#vpa-recommender-kind-only-opt-in)).

The dizzy load/chaos stack is **not installed by default** in the kind Quick
Start, and the production overlays (`deploy/bases/operators/`) ship none of it.
Opt in by setting `WITH_DIZZY=true` before `make deploy-infra`:

```bash
WITH_DIZZY=true make deploy-infra
```

This applies the kind-only overlay at `deploy/overlays/kind/dizzy/` and waits for the
`dizzy-victoria-metrics` and `dizzy-grafana` HelmReleases to become Ready.
Grafana serves the dizzy dashboards at `https://dizzy.127-0-0-1.nip.io`; append
`:<KIND_HOST_PORT>` when that override is set to something other than 443. To
drive a soak, run the `make dizzy-keystone` or `make dizzy-glance` targets
documented in [dizzy Chaos Testing](./reference/testing/dizzy-chaos-testing.md).

Every **fresh** kind cluster pulls every third-party image (from `docker.io`,
`ghcr.io`, `registry.k8s.io`, `quay.io`, and the per-project vanity registry
`oci.external-secrets.io`) from its upstream registry inside the node's
containerd. If you recreate the cluster many times a
day, the same images are fetched over the wire again and again. That is slow,
and it exposes you to Docker Hub rate limits and transient upstream flakes.
`kind load docker-image` only helps for the handful of images you build
yourself; it does nothing for the dozen-plus third-party images the infra
stack pulls.

Opt in to a **transparent local pull-through cache** by setting
`WITH_REGISTRY_CACHE=true` before `make deploy-infra`:

```bash
WITH_REGISTRY_CACHE=true make deploy-infra
```

This starts one small [distribution registry](https://distribution.github.io/distribution/)
(`registry:2`) container per upstream registry, in pull-through proxy mode, on
the `kind` Docker network, and wires every node's containerd at them via a
registry mirror (`/etc/containerd/certs.d/<host>/hosts.toml`). Each registry is
backed by a persistent Docker volume, so the cache persists through `kind delete` and
recreate cycles. It is fully transparent: no `spec.image` or chart `image:`
edits, no `localhost:5000/...` rewrites. A
workload referencing `ghcr.io/c5c3/keystone:2026.2` is served from the local
cache on the second pull, and the distribution proxy streams each blob from
the upstream while caching it inline, so even the first (cold) pull runs at
roughly origin speed. Mirror entries advertise `pull` + `resolve` capabilities,
so containerd falls back to the origin registry whenever a cache is down.

The cache is **off by default**. The default `make deploy-infra` (flag unset)
is unaffected: the containerd mirror patch is injected only into the
deploy-time kind config, never into the checked-in `hack/kind-config.yaml`. In
CI, the `e2e-chaos` and `e2e-chaos-random` jobs turn it on. The self-hosted
runners keep the proxies and their volumes between jobs, so a runner that ran
one of those jobs before serves the image layers it pulled then from its own
disk. Every other CI job runs without the cache.

A plain `make teardown-infra` **leaves the caches running** for the next deploy.
To reclaim the disk and start cold, purge them explicitly:

```bash
PURGE_REGISTRY_CACHE=true make teardown-infra
```

Each cache deletes a blob 7 days after it fetched it. Caches an older checkout
started keep every blob, because they run without storage deletion; purge them
once, and the next `WITH_REGISTRY_CACHE=true make deploy-infra` starts them
with it.

Because the containerd mirror is configured at cluster-creation time, enabling
the cache takes effect on a **freshly created** cluster (`make teardown-infra`
then `WITH_REGISTRY_CACHE=true make deploy-infra`).

---

## Step 4: Open the Headlamp UI

The kind overlay ships [Headlamp](https://headlamp.dev/) with the Flux plugin preloaded, so
you can watch Steps 5 to 9 reconcile live (and, if you enabled `WITH_PROMETHEUS=true`, jump to
[Step 4c](#step-4c-grafana-ui) for the Grafana UI). Wait for the HelmRelease to become Ready, then
get a token, port-forward, and open the UI:

```bash
kubectl wait helmrelease/headlamp \
  -n headlamp-system \
  --for=condition=Ready \
  --timeout=300s

kubectl create token headlamp -n headlamp-system --duration=8h
kubectl port-forward svc/headlamp -n headlamp-system 8080:80
```

Open `http://localhost:8080`, paste the token. The sidebar shows **Flux → Helm Releases /
Kustomizations / Sources** alongside the standard resources. The `headlamp` ServiceAccount is
bound to a read-only ClusterRole covering Flux toolkit API groups and the CobaltCore OpenStack CRDs.

### Accessing the Flux UI

The Headlamp Flux plugin is the primary Flux UI used by this project. The Flux
Operator also provides a Web UI
([fluxoperator.dev/web-ui](https://fluxoperator.dev/web-ui/)) that the kind
overlay installs as a separate demo release.
[Step 4a: Open the Flux Web UI](#step-4a-flux-web-ui) covers how to reach it.
Once Headlamp is open and you are authenticated, click **Flux** in the left sidebar
to switch into the Flux views:

| Pane | Shows |
|------|-------|
| **Helm Releases** | Every `HelmRelease` with reconciliation status, last applied revision, and the values that were rendered |
| **Kustomizations** | `Kustomization` objects (empty in the kind Quick Start because `FluxInstance` has no `spec.sync` block) |
| **Sources** | `HelmRepository` objects (and `GitRepository`/`OCIRepository` if present) with the last successful fetch and artifact revision |

Headlamp shows the resources listed above, but it does not replace every Flux CLI
command or expose all controller logs. Use the Flux Web UI in Step 4a for the
flux-operator resources, and the optional Flux CLI for diagnostics not covered by
these views.

---

## Step 4a: Open the Flux Web UI {#step-4a-flux-web-ui}

The kind overlay also ships the flux-operator's own
[Flux Web UI](https://fluxoperator.dev/web-ui/) as a demo surface (and, alongside it,
the optional Grafana UI from [Step 4c](#step-4c-grafana-ui) when `WITH_PROMETHEUS=true`).
This is a kind-only convenience. The production `deploy/bases/operators/` overlay keeps the
Web UI disabled (no token, no TLS, no Ingress) until the upstream project ships token
auth, TLS termination, and an Ingress story suitable for a shared cluster. Forward the
service port and browse directly. The UI is reconciled asynchronously, so wait for its
HelmRelease before starting the port-forward:

```bash
kubectl wait --for=create helmrelease/flux-web \
  -n flux-system \
  --timeout=300s

kubectl wait helmrelease/flux-web \
  -n flux-system \
  --for=condition=Ready \
  --timeout=300s

kubectl port-forward svc/flux-web -n flux-system 9080:9080
```

Then open <http://localhost:9080>. No login is required.

The Web UI complements Headlamp (Step 4) by rendering the three flux-operator-specific
Custom Resources that the generic Headlamp Flux plugin does not know about: `ResourceSet`
and `ResourceSetInputProvider` (the operator's templating primitives) and `FluxReport`
(the rolled-up installation status of every Flux controller). Standard `HelmRelease`,
`Kustomization`, and `Source` views are still easier to read in Headlamp.

---

## Step 4b: Open the OpenBao UI {#step-4b-openbao-ui}

The kind overlay enables the OpenBao web UI as a demo surface (the optional
Grafana UI is covered separately in [Step 4c](#step-4c-grafana-ui)). This is a
kind-only convenience. The production flux-system overlay keeps `ui = false` in the HA
Raft config. Forward the client port and log in with the root token that
`make deploy-infra` already seeded into the cluster:

```bash
kubectl port-forward svc/openbao -n shared-services 8200:8200
```

> **Service selection:** `kubectl get svc -n shared-services` lists both OpenBao
> services (alongside the Garage ones sharing that namespace).
> Forward `svc/openbao` (the client `ClusterIP` service that also fronts the UI),
> **not** `svc/openbao-internal` (the headless Service used for Raft peer
> discovery between OpenBao pods).

In a second terminal, extract the root token from the `openbao-init-keys` Secret.
It grants full OpenBao access; keep the terminal output private and do not paste it
into logs:

```bash
export BAO_TOKEN=$(kubectl get secret openbao-init-keys -n shared-services \
  -o jsonpath='{.data.init-output}' | base64 -d | jq -r '.root_token')
echo "$BAO_TOKEN"
```

### Present a client certificate (mutual TLS)

The listener enforces **mutual TLS**: every connection must present a client certificate that
chains to the in-cluster CA *before* the application-layer token login runs. A browser without
one never reaches the login screen: the TLS handshake is reset, which the tooling surfaces as
`connection reset by peer` / `lost connection to pod`. The kind overlay matches the production
mTLS posture here.

Build a PKCS#12 bundle from the `openbao-client-tls` Secret. Its keypair is signed by the same
CA as the server cert, `openbao-ca` (ClusterIssuer `openbao-ca-issuer`), and the listener
verifies only chain-to-CA (not SANs) on client auth, so this certificate is accepted. Keep
the exported key and bundle in a private temporary directory; do not leave them in the
repository. The `umask` also makes subsequently created files private in this shell:

```bash
umask 077
OPENBAO_CERT_DIR=$(mktemp -d "${TMPDIR:-/tmp}/openbao-client.XXXXXX")
echo "$OPENBAO_CERT_DIR"
```

Confirm the temporary directory was created, then export the certificate files.
OpenSSL prompts for a passphrase to protect the bundle:

```bash
kubectl get secret openbao-client-tls -n shared-services \
  -o jsonpath='{.data.tls\.crt}' | base64 -d > "$OPENBAO_CERT_DIR/openbao-client.crt"
kubectl get secret openbao-client-tls -n shared-services \
  -o jsonpath='{.data.tls\.key}' | base64 -d > "$OPENBAO_CERT_DIR/openbao-client.key"
kubectl get secret openbao-client-tls -n shared-services \
  -o jsonpath='{.data.ca\.crt}'  | base64 -d > "$OPENBAO_CERT_DIR/openbao-ca.crt"
openssl pkcs12 -export -inkey "$OPENBAO_CERT_DIR/openbao-client.key" \
  -in "$OPENBAO_CERT_DIR/openbao-client.crt" \
  -certfile "$OPENBAO_CERT_DIR/openbao-ca.crt" \
  -name "OpenBao Client (kind)" \
  -out "$OPENBAO_CERT_DIR/openbao-client.p12"
```

Keep the passphrase and directory private.

Import the bundle into Firefox once. This walkthrough is verified with Firefox;
Chrome, Edge, and Safari also accept client certificates but import them through
the OS keychain / system certificate store, so the menu path differs:

1. *Settings → Privacy & Security → Certificates → View Certificates…*
2. Tab **Your Certificates → Import…** → select `openbao-client.p12` from the
   directory printed above and enter the passphrase you chose.
3. *(Optional: removes the trust warning.)* Tab **Authorities → Import…** → select
   `openbao-ca.crt` from that directory → tick "Trust this CA to identify websites".
   The server certificate includes `127.0.0.1` as an IP subject alternative name.

Open `https://127.0.0.1:8200/ui/`. Firefox asks which client certificate to send: pick
**"OpenBao Client (kind)"**, then paste the root token to sign in.

After importing the certificate and, if desired, the CA, remove the temporary files in
the same terminal:

```bash
rm "$OPENBAO_CERT_DIR/openbao-client.crt" "$OPENBAO_CERT_DIR/openbao-client.key" \
  "$OPENBAO_CERT_DIR/openbao-ca.crt" "$OPENBAO_CERT_DIR/openbao-client.p12"
rmdir "$OPENBAO_CERT_DIR"
unset BAO_TOKEN OPENBAO_CERT_DIR
```

For the full token lifecycle, secret engines, auth methods, and the bootstrap sequence that
produced this token, see
[OpenBao Bootstrap Procedure: Running the Full Bootstrap](./reference/infrastructure/openbao-bootstrap.md#running-the-full-bootstrap).

---

## Step 4c: Open the Grafana UI {#step-4c-grafana-ui}

The kind overlay can ship a slimmed-down `kube-prometheus-stack` (Prometheus +
Grafana + the prometheus-operator) under the `monitoring` namespace. This is a
**kind-only opt-in**: production overlays (`deploy/bases/operators/`) omit the
stack so production clusters can wire their own Prometheus. If you have not
already opted in, see the Prometheus and Grafana opt-in instructions in
[Step 3](#step-3-deploy-the-infrastructure-stack) (`WITH_PROMETHEUS=true make deploy-infra`).

Forward the Grafana service port:

```bash
kubectl port-forward svc/kube-prometheus-stack-grafana -n monitoring 3000:80
```

Open `http://localhost:3000` and sign in with the chart's default credentials:

```
username: admin
password: prom-operator
```

> **Default credentials only:** these are the upstream `kube-prometheus-stack`
> defaults baked into the kind overlay for convenience. Do not reuse them in
> any cluster reachable beyond your laptop.

Once signed in, navigate to **Dashboards → Keystone Operator** to see the
bundled dashboard sourced from `operators/keystone/dashboards/keystone-operator.json`
(reconcile p95, error rate, and the keystone-operator metrics).

### Sanity-check: Prometheus targets

In a second terminal, port-forward Prometheus:

```bash
kubectl port-forward svc/kube-prometheus-stack-prometheus -n monitoring 9090:9090
```

In another terminal, confirm the keystone-operator ServiceMonitor scrape target
is `up`. The query path
(`/api/v1/targets?state=active`) is the same one the chainsaw suite
issues against the in-cluster Service, so a green local check matches what
CI exercises:

```bash
curl -fsS 'http://localhost:9090/api/v1/targets?state=active' \
  | jq '.data.activeTargets[] | select(.labels.job=="keystone-operator") | {health, lastScrape: .lastScrape}'
```

A healthy target reports `"health": "up"`. An empty result means Prometheus has
no active target with that job label. Check that the operator's ServiceMonitor
exists and that Prometheus selects it. If the ServiceMonitor is missing, rerun
`WITH_PROMETHEUS=true make deploy-infra` to enable
`monitoring.serviceMonitor.enabled`.

For non-kind clusters (production overlays, shared dev clusters, anything that
already runs Prometheus), follow
[Enable Keystone Operator Metrics](./guides/keystone/enable-keystone-operator-metrics.md)
instead. That guide covers connecting an externally managed Prometheus to the
operator's ServiceMonitor and is the canonical non-kind path.

---

## Step 5: Deploy the Keystone operator

The Keystone operator is distributed as a Helm chart. There are two ways to deploy it depending on
your goal.

### Option A: From GHCR (recommended for users)

Install the published chart directly from the GHCR OCI registry. Flux reconciles updates
automatically:

```bash
# Add the HelmRepository source (already present if you ran make deploy-infra)
kubectl apply -f deploy/bases/operators/sources/c5c3-charts.yaml

# Apply the HelmRelease — Flux installs the chart and keeps it reconciled
kubectl apply -f deploy/bases/operators/releases/keystone-operator.yaml

# Wait until the operator is Ready
kubectl wait helmrelease/keystone-operator \
  -n keystone-system \
  --for=condition=Ready \
  --timeout=120s
```

The `HelmRelease` references chart version `>=0.8.0 <1.0.0` from the `c5c3-charts` repository and
deploys 2 replicas with leader election enabled.

### Option B: From the local Helm chart (recommended for development)

Build the operator image, load it into kind, and install the chart directly from the repository.
Step 1 builds the image with Nix, so it needs Nix with flakes on a Linux host; on macOS, use
Option A. See [Build and load locally](./reference/ci-cd/nix-image-build.md#build-and-load-locally).

```bash
# 1. Build the operator image
make image OPERATOR=keystone IMG=ghcr.io/c5c3/keystone-operator:dev

# 2. Load the image into the kind cluster (no registry needed)
kind load docker-image ghcr.io/c5c3/keystone-operator:dev --name cobaltcore

# 3. Pre-install CRDs so the API server watch cache is ready before the
#    operator starts (avoids missing initial watch events)
kubectl apply -f operators/keystone/helm/keystone-operator/crds/
kubectl wait crd --all --for condition=Established --timeout=60s

# 4. Install the chart
helm install keystone-operator \
  operators/keystone/helm/keystone-operator/ \
  -n keystone-system --create-namespace \
  --set image.repository=ghcr.io/c5c3/keystone-operator \
  --set image.tag=dev \
  --set image.pullPolicy=Never \
  --wait --timeout 120s
```

### Verify the operator is running

```bash
kubectl get pods -n keystone-system -l app.kubernetes.io/name=keystone-operator
```

Expected output:

```
NAME                                  READY   STATUS    RESTARTS   AGE
keystone-operator-6d7f9f4d5b-abc12   1/1     Running   0          30s
keystone-operator-6d7f9f4d5b-xyz99   1/1     Running   0          30s
```

---

## Step 6: Prepare and load the Keystone service image

The `Keystone` CR references a service image that runs the actual OpenStack Keystone API. Either
pull the pre-built image from GHCR or build it locally. Run **one option only**; both options
produce the same image reference and load it into the `cobaltcore` kind cluster.

Set the release you want to work with. The default is the most recent release; update this variable
whenever a new release is available:

```bash
RELEASE=2026.2   # update to the target release
```

### Option A: Pull from GHCR (recommended)

```bash
docker pull ghcr.io/c5c3/keystone:"${RELEASE}"
kind load docker-image ghcr.io/c5c3/keystone:"${RELEASE}" --name cobaltcore
```

With Podman, keep `KIND_EXPERIMENTAL_PROVIDER=podman` exported from the
Prerequisites step:

```bash
podman pull ghcr.io/c5c3/keystone:"${RELEASE}"
kind load docker-image ghcr.io/c5c3/keystone:"${RELEASE}" --name cobaltcore
```

### Option B: Build locally

The keystone image is a flake attribute of the repository
([Nix Image Build](./reference/ci-cd/nix-image-build.md)). The build needs Nix
with flakes enabled:

```bash
# Build the image of the release and load it (replace `docker` with `podman`
# when using Podman)
nix build ".#keystone-${RELEASE//./_}-image"
./result | docker load

# Name it the way the Keystone CR references it
docker tag "keystone:${RELEASE}" "ghcr.io/c5c3/keystone:${RELEASE}"

# Load into kind
kind load docker-image "ghcr.io/c5c3/keystone:${RELEASE}" --name cobaltcore
```

---

## Step 7: Create a Keystone CR

Apply the following manifest to deploy a Keystone instance in **managed mode**. In this mode the
operator creates and manages the MariaDB database (via `clusterRef`) and configures Memcached
for session caching. The `spec.gateway` block attaches the Keystone API to the
`openstack-gw` Gateway provisioned in Step 3, so the service is reachable at
`https://keystone.127-0-0-1.nip.io/v3` from your workstation with no port-forward.
Replace `<RELEASE>` with the same value used in Step 6 (e.g. `2026.2`):

```yaml
# keystone.yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: ghcr.io/c5c3/keystone
    tag: "<RELEASE>"   # e.g. 2026.2, must match the image loaded in Step 6
  database:
    clusterRef:
      name: openstack-db
    database: keystone
    secretRef:
      name: keystone-db
  cache:
    clusterRef:
      name: openstack-memcached
    backend: dogpile.cache.pymemcache
  fernet:
    rotationSchedule: "0 0 * * 0"   # weekly rotation, every Sunday at midnight
    maxActiveKeys: 3
  bootstrap:
    adminUser: admin
    adminPasswordSecretRef:
      name: keystone-admin
    region: RegionOne
  # Gateway API attachment — routes https://keystone.127-0-0-1.nip.io/v3 to
  # the keystone Service via the shared openstack-gw Gateway.
  gateway:
    parentRef:
      name: openstack-gw
    hostname: keystone.127-0-0-1.nip.io
    path: /
```

The hostname uses [nip.io](https://nip.io/), a free wildcard DNS service. Any hostname of the form
`anything.<ip-with-dashes>.nip.io` resolves to `<ip>`. `keystone.127-0-0-1.nip.io`
resolves to `127.0.0.1` without changing `/etc/hosts`. The kind config maps
host port `443` to container port `31443`.

```bash
kubectl apply -f keystone.yaml
```

::: details Variant: when `KIND_HOST_PORT=8443` was used in Step 2
If you exported `KIND_HOST_PORT=8443` before `make deploy-infra`, the
endpoint is reachable at `https://keystone.127-0-0-1.nip.io:8443/v3`
instead of the default `:443`. The Gateway API `hostname` field stays
unchanged (Gateway API hostnames carry no port, since the HTTPRoute matches
the SNI / Host header), but `spec.bootstrap.publicEndpoint` must be set
explicitly so the issued service catalog points at the same `:8443` URL
external clients reach. Apply this CR instead:

```yaml
# keystone.yaml
apiVersion: keystone.openstack.c5c3.io/v1alpha1
kind: Keystone
metadata:
  name: keystone
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: ghcr.io/c5c3/keystone
    tag: "<RELEASE>"   # e.g. 2026.2, must match the image loaded in Step 6
  database:
    clusterRef:
      name: openstack-db
    database: keystone
    secretRef:
      name: keystone-db
  cache:
    clusterRef:
      name: openstack-memcached
    backend: dogpile.cache.pymemcache
  fernet:
    rotationSchedule: "0 0 * * 0"
    maxActiveKeys: 3
  bootstrap:
    adminUser: admin
    adminPasswordSecretRef:
      name: keystone-admin
    region: RegionOne
    # Catalog URL must include the host-side port that KIND_HOST_PORT set.
    publicEndpoint: https://keystone.127-0-0-1.nip.io:8443/v3
  gateway:
    parentRef:
      name: openstack-gw
    hostname: keystone.127-0-0-1.nip.io   # no port — Gateway API hostnames are SNI/Host only
    path: /
```

When verifying access (see [Access Keystone from your local machine](#access-keystone-from-your-local-machine)),
substitute `:8443` everywhere the default guide writes `https://keystone.127-0-0-1.nip.io/v3`,
e.g. `export OS_AUTH_URL=https://keystone.127-0-0-1.nip.io:8443/v3`.

`kubectl get keystone` will report the same `:8443` URL in the `ENDPOINT`
column once the CR reconciles: the operator mirrors
`spec.bootstrap.publicEndpoint` into `status.endpoint` whenever it is set,
so the externally reachable URL, the issued service catalog, and
`status.endpoint` stay aligned. The webhook rejects a
`publicEndpoint` whose host differs from `spec.gateway.hostname`, so
drift between the catalog URL and the HTTPRoute hostname is caught at
admission time.
:::

---

## Step 8: Wait for Keystone to become Ready

The operator reconciles the CR through sixteen sub-conditions before the
aggregate `Ready` condition is set. All are always reported; conditions tied to
an optional spec field carry a "not required" / "disabled" reason when that
field is unset:

| Condition | What it waits for |
|-----------|-------------------|
| `SecretsReady` | `keystone-db` and `keystone-admin` Secrets are available |
| `FernetKeysReady` | Fernet key Secret and CronJob created |
| `CredentialKeysReady` | Credential key Secret and rotation CronJob exist (`spec.credentialKeys` tunes schedule and max active keys) |
| `DatabaseReady` | `db_sync` Job completed successfully |
| `DatabaseTLSReady` | Database TLS client certificate issued, or `NotRequired` when `spec.database.tls` is unset |
| `PolicyValidReady` | `spec.policyOverrides` validated against `oslo.policy` |
| `DeploymentReady` | Keystone API Deployment has available replicas |
| `KeystoneAPIReady` | Keystone API is responding to `/v3` health probes |
| `HPAReady` | HorizontalPodAutoscaler created (if `spec.autoscaling` is set) |
| `VPAReady` | VerticalPodAutoscaler applied, or `VPANotRequired` when `spec.deployment.verticalAutoscaling` is unset |
| `NetworkPolicyReady` | NetworkPolicy created (if `spec.networkPolicy` is set) |
| `HTTPRouteReady` | Gateway API HTTPRoute reconciled, or not required when `spec.gateway` is unset |
| `BootstrapReady` | Bootstrap Job completed (admin user, region, endpoints) |
| `TrustFlushReady` | Trust-flush CronJob created (defaults to hourly) |
| `PasswordRotationReady` | Scheduled admin-password rotation reconciled, or `RotationDisabled` when `spec.passwordRotation` is unset |
| `IdentityBackendsReady` | Attached identity backends projected, or `IdentityBackendsNotRequired` when none is attached |

Watch the conditions with:

```bash
kubectl get keystone keystone -n openstack -w
```

Or wait for `Ready=True`:

```bash
kubectl wait keystone/keystone \
  -n openstack \
  --for=condition=Ready \
  --timeout=5m
```

Expected output (once reconciled):

```
keystone.keystone.openstack.c5c3.io/keystone condition met
```

---

## Step 9: Verify the deployment

### Check all owned resources

```bash
# Deployment and Service
kubectl get deployment,service -n openstack -l app.kubernetes.io/instance=keystone

# Fernet rotation CronJob and Secret
kubectl get cronjob,secret -n openstack -l app.kubernetes.io/instance=keystone

# ConfigMap (name includes a content-hash suffix)
kubectl get cm -n openstack | grep keystone-config-
```

### Query the Keystone API

Run a one-shot pod inside the cluster to reach the API service:

```bash
kubectl run curl-test \
  --image="ghcr.io/c5c3/keystone:${RELEASE}" \
  --rm -i --restart=Never \
  --command -- python3 -c \
  "import urllib.request; print(urllib.request.urlopen('http://keystone.openstack.svc:5000/v3').read().decode())"
```

A successful response returns a JSON document beginning with `{"version": {"id": "v3", ...}}`.

### Inspect conditions in detail

```bash
kubectl get keystone keystone -n openstack -o jsonpath='{.status.conditions}' | jq .
```

---

## Access Keystone from your local machine

The Keystone CR from Step 7 attaches to the `openstack-gw` Gateway and is exposed at
`https://keystone.127-0-0-1.nip.io/v3`. The kind cluster's `extraPortMappings` bridges the
host's TCP :443 to the Envoy proxy's NodePort `31443`, so the endpoint resolves directly
to `127.0.0.1` via the [nip.io](https://nip.io/) wildcard DNS service, with no `/etc/hosts`
edit and no `kubectl port-forward` required.

The figure follows such a request from the workstation to the Keystone pods.
[The request path, hop by hop](#request-path) names each hop and where a first run stops.

![The path of a request from the workstation to an OpenStack API on the kind devstack, in six numbered hops. Hop 1: the public nip.io service resolves {svc}.127-0-0-1.nip.io to 127.0.0.1. Hop 2: the client connects to 127.0.0.1 on the host port, which is 443 or the value of KIND_HOST_PORT. Hop 3: the extraPortMappings entry of hack/kind-config.yaml forwards the host port to port 31443 of the kind node, the NodePort of the Envoy proxy Service in envoy-gateway-system. Hop 4: the Service hands the connection to the Envoy proxy, which serves the Gateway openstack-gw in the namespace openstack, with one HTTPS listener per hostname and the certificate Secret {svc}-nip-io-tls. Hop 5: the HTTPRoute, which the service operator renders from spec.gateway of the service resource, sends the request to the Service by hostname and path. Hop 6: the Service reaches the pods over plain HTTP. The publicEndpoint of the service resource is the public URL in the catalog and has to carry the host port. Two paths leave hops out: a port-forward to the Service, started by hand, skips hops 1 to 5, and the metal-stack lab forwards local port 8443 to the Envoy proxy Service in place of hops 2 and 3.](./diagrams/quickstart-request-path.svg)

::: warning Did you set `KIND_HOST_PORT=8443` in Step 2?
Then the endpoint is `https://keystone.127-0-0-1.nip.io:8443/v3` instead of the
default `:443`. Substitute `:8443` everywhere this section writes
`https://keystone.127-0-0-1.nip.io/...`, including `OS_AUTH_URL`, the verification
`curl`, and any URL printed by `openstack catalog`. The Gateway hostname and the
extracted CA from Option B are unchanged; only the port differs. The matching
`spec.bootstrap.publicEndpoint` is shown in the `KIND_HOST_PORT=8443` variant
block at the end of Step 7.
:::

### Step 1: Export OpenStack credentials

Read the admin password directly from the cluster and set the standard OpenStack
environment variables against the nip.io endpoint:

```bash
export OS_AUTH_URL=https://keystone.127-0-0-1.nip.io/v3
export OS_USERNAME=admin
export OS_PASSWORD=$(kubectl get secret keystone-admin -n openstack -o jsonpath='{.data.password}' | base64 -d)
export OS_PROJECT_NAME=admin
export OS_USER_DOMAIN_NAME=Default
export OS_PROJECT_DOMAIN_NAME=Default
```

### Step 2: Verify access

Check that the API responds and that authentication works:

```bash
# Unauthenticated version endpoint (-k skips verification; see below)
curl -k https://keystone.127-0-0-1.nip.io/v3

# Authenticated token request (requires python-openstackclient)
openstack --insecure token issue
```

A successful `curl` response begins with `{"version": {"id": "v3", ...}}`. A successful
`openstack token issue` prints a table with the issued token and its expiry.

> **Note:** The service catalog returned by Keystone contains cluster-internal endpoint URLs
> (e.g. `http://keystone.openstack.svc.cluster.local:5000/v3`). Only `identity` commands
> that authenticate directly against `OS_AUTH_URL` work through the Gateway. Commands that
> resolve other service endpoints from the catalog (Nova, Neutron, …) require additional
> Gateway routes or port-forwards for each service.

### Accept the self-signed certificate

The Gateway terminates TLS with a certificate issued by the in-cluster
`selfsigned-cluster-issuer`, which is not in any OS trust store. Pick one of:

**Option A: quick, one-off local checks.** `--insecure` disables TLS certificate
verification. Use it only with this local kind endpoint; the token command sends
the admin password.

```bash
curl -k https://keystone.127-0-0-1.nip.io/v3
openstack --insecure token issue
# Or set the environment variable once per shell:
export OS_INSECURE=true
```

**Option B: trust the issuer (recommended for repeated use).** Extract the
self-signed CA from the cluster and point OpenStack tooling at it.

```bash
# Extract the issuer's CA bundle to a local file
kubectl get secret keystone-nip-io-tls -n openstack \
  -o jsonpath='{.data.ca\.crt}' | base64 -d > keystone-ca.crt
export OS_CACERT="$(pwd)/keystone-ca.crt"

# Now curl and the OpenStack CLI accept the cert
curl --cacert "$OS_CACERT" https://keystone.127-0-0-1.nip.io/v3
openstack token issue
```

### Fallback: `kubectl port-forward` {#fallback-kubectl-port-forward}

If the Gateway is unavailable (Envoy still reconciling, nip.io blocked by a corporate
resolver, or you are debugging the in-cluster Service directly), fall back to
port-forwarding the `keystone` Service and pointing `OS_AUTH_URL` at `localhost`:

```bash
# In a separate terminal:
kubectl port-forward svc/keystone -n openstack 5000:5000

# Then, in your shell:
export OS_AUTH_URL=http://localhost:5000/v3
curl http://localhost:5000/v3
openstack token issue
```

This reaches the ClusterIP Service directly and bypasses the Gateway data plane entirely.

### The request path, hop by hop {#request-path}

The numbers are those of the figure at the top of this section.

1. Name resolution. `keystone.127-0-0-1.nip.io` resolves to `127.0.0.1` through
   the public nip.io service. A resolver with DNS rebind protection drops that
   answer, and `curl` fails with `Could not resolve host`. The tip in
  [Step 7 of the Quick Start (ControlPlane)](./quick-start-controlplane.md#step-7-verify)
   has the `/etc/hosts` entries and the `--resolve` form.
2. Host port. The client connects to `127.0.0.1` on port `443`, or on the port
   `KIND_HOST_PORT` names. kind binds that port when it creates the cluster, so
   a host that may not bind a port below 1024 fails in
  [Step 2](#step-2-create-the-kind-cluster) already, with
   `bind: permission denied` or a missing `vmnetd` socket.
3. Port mapping and NodePort. The `extraPortMappings` entry of
   `hack/kind-config.yaml` forwards the host port to port `31443` of the kind
   node. That is the NodePort of the Envoy proxy Service in
   `envoy-gateway-system`, which the `EnvoyProxy` `envoy-nodeport` pins.
4. Envoy proxy and Gateway. The Service hands the connection to the Envoy proxy
   on port `443`. Envoy serves the `Gateway` `openstack-gw` in `openstack`,
   which has one HTTPS listener per hostname. The server name of the TLS
   handshake selects the listener, and the listener ends TLS with the
   certificate in the Secret `keystone-nip-io-tls`. `selfsigned-cluster-issuer`
   issued it, so the client needs `--insecure` or the CA file of
   [Accept the self-signed certificate](#accept-the-self-signed-certificate).
5. HTTPRoute. The keystone-operator renders the `HTTPRoute` `keystone` from
   `spec.gateway` of the Keystone CR. The route attaches to `openstack-gw`,
   matches the hostname and the path prefix, and names the Service `keystone`
   on port `5000` as its backend. Until the Gateway accepts the route, the CR
   reports `HTTPRouteReady=False` with the reason `HTTPRouteNotAccepted`, and a
   hostname without a route answers `404`.
6. Service and pods. Envoy forwards the request over plain HTTP to the pods
   behind the Service `keystone`.

The catalog decides where the request after the token goes. Keystone hands the
client the public URL of each service, and for the identity service that is
`spec.bootstrap.publicEndpoint`. With `KIND_HOST_PORT=8443` it has to carry
`:8443`, as in the variant at the end of
[Step 7](#step-7-create-a-keystone-cr). The CR of Step 7 itself sets no
`publicEndpoint`, so its catalog holds the cluster-internal URL that the note
in [Verify access](#step-2-verify-access) describes. A
`ControlPlane` service block without `publicEndpoint` advertises
`https://<hostname>` on port `443`, which is why the CR of the
[Quick Start (ControlPlane)](./quick-start-controlplane.md) carries a
`publicEndpoint` with `:8443` for every API.

Two paths leave hops out. The [fallback](#fallback-kubectl-port-forward)
forwards a local port to the Service `keystone` and skips hops 1 to 5, TLS
included. The [Quick Start (metal-stack)](./quick-start-metal-stack.md) has no
host port to map, so it forwards local port `8443` to the Envoy proxy Service,
in place of hops 2 and 3.

---

## Next steps

Keystone is running, you can reach the API, and you have admin credentials. The
follow-up guides below cover everything you will actually do with the CR:

| Guide | When to read it |
|-------|-----------------|
| [Observability & Diagnostics](./guides/observability.md) | First stop when something is not `Ready`: how to read conditions, events, and status fields |
| [Day 2 Operations](./guides/day-2-operations.md) | Scale, upgrade the OpenStack release, rotate Fernet keys manually |
| [Advanced Configuration](./guides/advanced-configuration.md) | Brownfield database, autoscaling, network policy, free-form INI, and pointers to every other `spec.*` option |
| [Attach an OIDC Federation Backend](./guides/keystone/oidc-federation.md) | Federate Keystone with an OpenID Connect identity provider (Keycloak walkthrough) |

For the full field reference of the Keystone CR, see
[Keystone CRD API Reference](./reference/keystone/keystone-crd.md).

---

## Running the E2E test suite

The project ships a [Chainsaw](https://kyverno.github.io/chainsaw/) test suite
for operator behaviour. With the cluster running from the steps above, execute:

```bash
# Chainsaw discovers every suite under tests/e2e/ and runs up to 4 in parallel.
make e2e

# Or target a specific suite
chainsaw test \
  --config tests/e2e/chainsaw-config.yaml \
  tests/e2e/keystone/basic-deployment/
```

A representative selection of the suites under `tests/e2e/keystone/` (the
directory itself is the canonical inventory; see the
[E2E test reference](./reference/testing/keystone-e2e-tests.md) for the full
catalogue):

| Suite | What it validates |
|-------|-------------------|
| `basic-deployment` | Full happy-path reconciliation, API accessibility |
| `missing-secret` | Recovery when a referenced Secret is absent |
| `fernet-rotation` | Manual key rotation with in-place delivery (no rollout) |
| `scale` | Replicas scale from 3 → 5 → 2 → 1; the PDB policy changes at one replica |
| `deletion-cleanup` | All owned resources are garbage-collected on CR deletion |
| `policy-overrides` | `oslo.policy` ConfigMap integration |
| `middleware-config` | WSGI `api-paste.ini` middleware pipeline customization |
| `brownfield-database` | Uses an explicit database host; checks that the operator creates no Database, User, or Grant CRs for the Keystone CR |
| `image-upgrade` | Patches the image tag and verifies the Deployment image, available replica, and Keystone `Ready` condition |
| `invalid-cr` | Webhook rejects invalid cron expressions and duplicate plugins |

JUnit XML reports are written to `_output/reports/` after each run.

---

## Running Tempest API tests

With the Keystone CR Ready from Step 8, validate the identity API with the
OpenStack Tempest test suite. This runner uses Docker to run the test container.
It does not invoke Podman directly; a Podman setup needs a Docker-compatible
CLI and daemon endpoint.

On Linux x86_64 or aarch64 with Nix and Docker, build the image from the
`2026.2` pins and run the matching tests:

```bash
RELEASE=2026.2 SERVICE=keystone hack/run-tempest.sh
```

On macOS, use the published Tempest image instead. The local image build
supports Linux x86_64 and aarch64 only:

```bash
RELEASE=2026.2 BUILD_IMAGE=false \
  TEMPEST_IMAGE=ghcr.io/c5c3/tempest:2026.2 SERVICE=keystone \
  hack/run-tempest.sh
```

The script then:

1. Builds the Tempest container image from the pinned versions in `releases/2026.2/test-refs.yaml`, unless `BUILD_IMAGE=false`
2. Establishes a port-forward to the Keystone API (skipped if one is already running)
3. Runs the identity tests defined in `tests/tempest/keystone-2026-2/`

Results are written to `_output/tempest/`:

| File | Content |
|------|---------|
| `tempest-results.xml` | JUnit XML, which you can open in your IDE or import into a CI viewer |
| `tempest.subunit` | Raw subunit stream for further processing |

The published-image command above also works on Linux when you want to skip the local image build.

---

## Teardown

Delete the kind cluster and all its resources:

```bash
make teardown-infra
```

This runs `kind delete cluster --name cobaltcore` and removes all local state.