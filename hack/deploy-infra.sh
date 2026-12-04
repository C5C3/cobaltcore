#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/deploy-infra.sh — Deploy full infrastructure stack to a kind cluster, or,
# under EXTERNAL_CLUSTER=true, onto the cluster the current kubeconfig context
# points at.
#
# Implements the 8-step deployment sequence:
#   1. Create kind cluster (using hack/kind-config.yaml); under
#      EXTERNAL_CLUSTER=true no cluster is created and the current context is
#      checked instead (check_external_cluster)
#   2. Install flux-operator + apply FluxInstance — applies the
#      ControlPlane flux-operator release, then the bootstrap-scope
#      namespaces.yaml + fluxinstance.yaml, then waits for FluxInstance/flux
#      Ready so the Flux toolkit CRDs are registered before Step 3.
#   3. Apply base kustomize overlay (namespaces, HelmRepositories, HelmReleases)
#   4. Wait for HelmReleases to become Ready (cert-manager first, then its
#      webhook admitting a dry-run, then TLS prerequisites for OpenBao,
#      then remaining releases)
#   5. Apply infrastructure kustomize overlay (CRD-dependent resources)
#   6. Wait for OpenBao pods to become Ready
#   7. Bootstrap OpenBao (init, unseal, configure)
#   8. Wait for ExternalSecrets to sync
#
# Under EXTERNAL_CLUSTER=true, WITH_CEPH=true adds the lab Ceph: Step 3 applies
# the Rook operator overlay ceph/ of the overlay root, Phase 3 waits for its
# HelmRelease rook-ceph, Step 5 applies ceph/cluster/ once the Rook CRDs are
# registered, and after Step 8 the run waits for the CephCluster to report
# HEALTH_OK (wait_for_ceph_cluster) and for its two client keys to reach
# openstack through OpenBao (sync_ceph_client_keys).
#
# Fresh-cluster bootstrap installs flux-operator and
#   applies FluxInstance/flux without requiring the Flux CLI.
# wait_for_fluxinstance gates Step 3 on Ready=True.
# reconcile_helmrepository_sources replaces
#   `flux reconcile source helm` with a kubectl annotate loop.
# preflight_checks drops `flux` from required commands.
# Deploys full infrastructure stack to kind cluster.
# Applies manifests in two phases with health waits between.
# Invokes existing OpenBao bootstrap scripts from
#   deploy/bases/shared-openbao/bootstrap/.
# set -euo pipefail, SPDX Apache-2.0 header, feature ID.
# Configurable timeouts via environment variables.
# envoy-gateway HelmRelease is gated in Phase 3 and a
#   Gateway/openstack-gw Programmed=True wait runs after Step 5 (once the
#   EnvoyProxy CR that GatewayClass/envoy's parametersRef targets has been
#   applied via the infrastructure overlay), dumping describe +
#   envoy-gateway-system pod logs on timeout.
#
# Idempotent re-runs:
#   Re-running with the SAME parameters converges without errors and leaves a
#   healthy stack unchanged — steps either detect completed work and skip it
#   (cluster create, nofile cap, Gateway API CRDs, OpenBao init/bootstrap) or
#   apply their changes convergently (kubectl apply / upserts).
#   Re-running with ADDITIONAL opt-in flags (e.g. WITH_METRICS_SERVER=true,
#   WITH_PROMETHEUS=true, WITH_CEPH=true) installs only the newly enabled
#   components and leaves the already-deployed ones untouched. A second run
#   with WITH_CEPH=true re-applies both Ceph kustomizations, finds the Ceph
#   healthy at once and forces the key sync again. Two flags are NOT additive:
#   WITH_REGISTRY_CACHE only takes effect on a cluster CREATED with it (the
#   mirror files stay inert otherwise — wire_node_registry_mirror warns), and
#   WITH_CONTROLPLANE on a provisioned standalone stack is a mode change (the
#   ControlPlane provisions its own MariaDB/Memcached), not an opt-in — start
#   from a fresh cluster for both.
#   Removing a previously enabled flag does NOT uninstall that run's components —
#   cleanup is hack/teardown-infra.sh's job.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------
CLUSTER_NAME="${CLUSTER_NAME:-cobaltcore}"
HELMRELEASE_TIMEOUT="${HELMRELEASE_TIMEOUT:-600}"
POD_TIMEOUT="${POD_TIMEOUT:-300}"
EXTERNALSECRET_TIMEOUT="${EXTERNALSECRET_TIMEOUT:-120}"
WEBHOOK_TIMEOUT="${WEBHOOK_TIMEOUT:-120}"
# Bounds wait_for_ceph_cluster under WITH_CEPH=true. The OSD preparation on
# NVMe/TCP block volumes takes minutes, so POD_TIMEOUT is too short.
CEPH_TIMEOUT="${CEPH_TIMEOUT:-900}"

# Host port that kind binds to forward into the Envoy data-plane NodePort
# (containerPort 31443). Defaults to 443 so the documented Quick Start URL
# `https://keystone.127-0-0-1.nip.io/v3` works unchanged on Linux + rootful
# Docker (the CI baseline). Override to a non-privileged port (e.g. 8443)
# on hosts that cannot bind <1024 — typical on macOS Docker Desktop without
# the `vmnetd` privileged helper, rootless Docker, or Podman. With an
# override, the endpoint becomes `https://keystone.127-0-0-1.nip.io:${KIND_HOST_PORT}/v3`
# and any sample CR's `spec.endpoints.public` must include the same `:PORT`
# suffix. See docs/quick-start.md.
KIND_HOST_PORT="${KIND_HOST_PORT:-443}"

# The kind config render_kind_config starts from. Defaults to the single
# control-plane-node hack/kind-config.yaml. The known alternative is
# hack/kind-config-multinode.yaml (one control plane plus two workers), for
# suites that need more than one schedulable node. A relative path resolves
# against the working directory of the `make deploy-infra` invocation, which is
# the repository root under `make`. The `:-` expansion means an explicitly empty
# KIND_CONFIG= falls back to the default rather than to an empty path.
#
# Two preconditions on any config passed here. Its control-plane node has to
# stay at nodes[0], because render_kind_config applies the KIND_HOST_PORT
# override to nodes[0] and nothing else — a config whose first node is a worker
# gets the wrong node's mapping rewritten, with no error. And it only takes
# effect on the run that creates the cluster; see warn_unused_kind_config for
# what happens otherwise.
KIND_CONFIG="${KIND_CONFIG:-${SCRIPT_DIR}/kind-config.yaml}"

# Soft/hard RLIMIT_NOFILE applied to every kind node's containerd after cluster
# creation (see cap_node_nofile). Docker Desktop ships containerd with
# LimitNOFILE=infinity, so pods inherit ~1e9 open files; uWSGI (the Keystone API
# server) then allocates memory proportional to the fd count at worker startup
# and is OOM-killed regardless of its memory limit. 1048576 matches the kind node
# container's own limit and is ample for every workload in this stack. Set to
# empty to skip the cap entirely (e.g. on a runtime that already ships a sane
# limit). See #546.
#
# Uses `-` (not `:-`) so an explicitly-empty NODE_NOFILE_LIMIT= opts out, while
# an unset variable still takes the 1048576 default.
NODE_NOFILE_LIMIT="${NODE_NOFILE_LIMIT-1048576}"

# Escape hatch for check_relocated_infrastructure. The guard aborts on a cluster
# that still carries the pre-relocation OpenBao namespace or GarageCluster, and
# the documented way past it deletes them — which destroys openbao-init-keys (the
# root token and every unseal-key share) and the raft PVCs behind it before the
# replacement stack has been proven. Set ALLOW_PRE_RELOCATION=true to let the two
# stacks coexist for a migration window instead: deploy-infra then warns and
# continues, leaving the retired instances running so their secrets can be read
# out first. This DEFERS the split-brain the guard describes, it does not resolve
# it — delete the old stack once the new one serves.
ALLOW_PRE_RELOCATION="${ALLOW_PRE_RELOCATION:-false}"

# Gates the opt-in Chaos Mesh overlay, the chaos-mesh/ of OVERLAY_ROOT: in kind
# mode deploy/overlays/kind/chaos-mesh and the host-side kernel-module load, under
# EXTERNAL_CLUSTER=true the overlay's chaos-mesh/, whose DaemonSet
# chaos-mesh-modules loads the modules on the nodes. Defaults to false so the
# kind Quick Start stays minimal; set WITH_CHAOS_MESH=true to enable
# chaos-engineering tests
WITH_CHAOS_MESH="${WITH_CHAOS_MESH:-false}"

# Gates the host-side load of the kernel modules the OVN chassis suites need
# (openvswitch for the Open vSwitch datapath, geneve for the tunnels between
# chassis). No kind overlay sits behind this flag; the ovn-operator is deployed
# the way every operator is. Defaults to false so the kind Quick Start needs no
# sudo; set WITH_OVN_KERNEL_MODULES=true on a host that runs those suites.
WITH_OVN_KERNEL_MODULES="${WITH_OVN_KERNEL_MODULES:-false}"

# Gates the opt-in kube-prometheus-stack overlay, the prometheus/ of
# OVERLAY_ROOT, which installs Prometheus + Grafana for visualising the
# operators' metrics: in kind mode deploy/overlays/kind/prometheus, under
# EXTERNAL_CLUSTER=true the overlay's prometheus/, which keeps the metrics on a
# volume and leaves the Namespace monitoring to the base. Defaults to false so
# the kind Quick Start stays minimal; set WITH_PROMETHEUS=true to install the
# monitoring stack.
WITH_PROMETHEUS="${WITH_PROMETHEUS:-false}"

# Gates the opt-in metrics-server kind overlay (deploy/overlays/kind/metrics-server)
# required by the HPA/autoscaling recipe: without a resource-metrics API the
# generated HorizontalPodAutoscaler reports `unknown/80%` and never scales.
# Defaults to false so the kind Quick Start stays minimal; set
# WITH_METRICS_SERVER=true to install it.
WITH_METRICS_SERVER="${WITH_METRICS_SERVER:-false}"

# Gates the opt-in VPA recommender kind overlay (deploy/overlays/kind/vpa), which the
# sizing measurement of hack/ci-vpa-recommendations.sh reads its
# recommendations from. Defaults to false so the kind Quick Start stays
# minimal; set WITH_VPA=true to install it. The recommender reads the
# resource-metrics API and has nothing to recommend without it, so
# WITH_VPA=true also installs metrics-server.
WITH_VPA="${WITH_VPA:-false}"
if [[ "${WITH_VPA}" == "true" ]]; then WITH_METRICS_SERVER=true; fi

# Gates the opt-in frr-k8s kind overlay (deploy/overlays/kind/frr-k8s), the
# per-node FRR DaemonSet the BGP fabric suite (tests/e2e-bgp-fabric/) peers
# from. The release stays inert until a node carries the label
# openstack.c5c3.io/frr-k8s=true. Defaults to false so the kind Quick Start
# stays minimal; set WITH_FRR_K8S=true to install it.
WITH_FRR_K8S="${WITH_FRR_K8S:-false}"

# Gates the opt-in dizzy overlay, the dizzy/ of OVERLAY_ROOT, which installs
# VictoriaMetrics + Grafana for dizzy load/chaos runs: in kind mode
# deploy/overlays/kind/dizzy, under EXTERNAL_CLUSTER=true the overlay's dizzy/, which
# keeps the metrics on a volume behind a ClusterIP Service. Defaults to false so
# the kind Quick Start stays minimal; set WITH_DIZZY=true to install.
WITH_DIZZY="${WITH_DIZZY:-false}"

# Gates the opt-in NFS storage stack: the NFS server in `openstack` plus the
# csi-driver-nfs mounter in `kube-system`. In kind mode it applies
# deploy/overlays/kind/nfs and gates the host-side load of the modules that stack needs,
# `nfs` plus `nfsv4` for the csi-driver-nfs node plugin; the server,
# NFS-Ganesha, runs in userspace and needs none. Under EXTERNAL_CLUSTER=true it
# applies the overlay's nfs/ instead, whose pods load those modules on the
# nodes, and loads nothing on the machine that runs this script. Defaults to
# false so the kind Quick Start stays minimal and needs no sudo; set
# WITH_NFS=true to install it. The server runs privileged, so the stack stays
# opt-in.
WITH_NFS="${WITH_NFS:-false}"

# Gates the opt-in lab Ceph, external cluster only: the Rook operator overlay,
# the ceph/ of OVERLAY_ROOT, in Step 3, the Ceph cluster overlay, its
# ceph/cluster/, in Step 5, and after Step 8 the health wait and the hand-off
# of the two client keys through OpenBao into openstack. There is no kind
# overlay: preflight_checks refuses WITH_CEPH=true in kind mode (Ceph on kind
# and in CI is #1339). Defaults to false; the OSD pods run privileged, so the
# stack stays opt-in.
WITH_CEPH="${WITH_CEPH:-false}"

# Gates the opt-in shared message-bus base (deploy/bases/messaging): a single
# small RabbitmqCluster named `shared-rabbitmq` in `openstack`. The standalone
# Cinder e2e suites need a real broker (each creates its own vhost on it), and
# the ControlPlane suites of #989 use the same one. Defaults to false so the
# kind Quick Start stays minimal; set WITH_MESSAGING=true to install it.
WITH_MESSAGING="${WITH_MESSAGING:-false}"

# Gates the opt-in transparent registry pull-through cache (#564). When true,
# deploy-infra brings up one small distribution-registry (registry:2/3) proxy
# per upstream registry on the `kind` Docker network (start_registry_cache),
# injects a containerd `config_path` registry-mirror patch into the rendered
# kind config (render_kind_config), and writes a `certs.d/<host>/hosts.toml`
# into every node so containerd resolves unmodified image refs
# (`ghcr.io/c5c3/keystone:…`) through the local cache (wire_node_registry_mirror).
# Each proxy has its own persistent Docker volume, so the cache survives
# `kind delete` / recreate cycles. Defaults to false so the default Quick Start
# and every job that does not set it are byte-for-byte unchanged. In CI the
# e2e-chaos and e2e-chaos-random jobs set it: hack/ci-create-kind-cluster.sh
# creates their cluster from a config rendered by render_kind_config, and the
# self-hosted runners keep the proxies and their volumes between jobs. Mirror
# entries advertise `capabilities = ["pull", "resolve"]`, so
# containerd falls back to the origin registry if a proxy is down: the cache can
# never hard-break a pull.
#
# The engine is the standard `registry` (CNCF distribution) in pull-through
# proxy mode, NOT Zot: distribution streams each blob from the upstream to
# containerd while caching it inline, so even a cold first pull runs at ~origin
# speed. Zot's `sync` extension copies the whole image into its own store before
# serving (returning 404s to containerd until the copy finishes), which makes a
# cold deploy slower, not faster — the wrong shape for transparent mirroring.
WITH_REGISTRY_CACHE="${WITH_REGISTRY_CACHE:-false}"

# Multi-arch distribution-registry image (linux/amd64 + linux/arm64) used for
# every pull-through cache container. Pinned by tag AND digest so a `docker pull`
# is reproducible and Renovate can bump both (see renovate.json → the
# docker.io/library/registry custom manager). Run in proxy mode purely via env
# vars (REGISTRY_PROXY_REMOTEURL, REGISTRY_STORAGE_DELETE_ENABLED; see
# start_registry_cache), so no config file has to be rendered or mounted — the
# image's default config serves the proxy on :5000 with filesystem storage at
# /var/lib/registry.
#
# Deliberately pinned to the 2.8.x line, NOT distribution 3.x: 3.x regressed
# pull-through proxying of GHCR-backed vanity registries — `oci.external-secrets.io`
# (an external-secrets vanity front for ghcr.io) 404s under registry:3.1.1 but
# serves fine under 2.8.3. renovate.json disables MAJOR bumps for this pin so it
# stays on 2.x until 3.x fixes the regression; minor/patch (2.8.x) still automerge.
REGISTRY_CACHE_IMAGE="registry:2.8.3@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"

# Docker network the proxies attach to. kind puts every node on a single
# user-defined bridge network named `kind` (shared across all clusters, not
# per-CLUSTER_NAME), whose embedded DNS resolves the proxy container names.
# Keeping the caches on this network — and NOT scoping their names by
# CLUSTER_NAME — lets a single warm cache serve every kind cluster on the host.
# Override only if you run kind with KIND_EXPERIMENTAL_DOCKER_NETWORK set.
KIND_DOCKER_NETWORK="${KIND_DOCKER_NETWORK:-kind}"

# The upstream registries fronted by the cache, one proxy each. Each entry is
# `<certs.d host>|<upstream URL>|<name suffix>`:
#   - certs.d host   — the directory name under /etc/containerd/certs.d/ and the
#                      registry namespace containerd resolves (e.g. docker.io).
#   - upstream URL    — the registry proxy's REGISTRY_PROXY_REMOTEURL AND the
#                      containerd `server` fallback (docker.io resolves to
#                      registry-1.docker.io).
#   - name suffix     — appended to `registry-cache-` for the container/volume
#                      names.
# A plain indexed array of pipe-delimited tuples (not an associative array) keeps
# this bash 3.2-compatible. The set is the five registry hosts a live
# WITH_CONTROLPLANE deploy actually pulls from, taken from a pod-image inventory:
# the four common hubs (docker.io, ghcr.io, registry.k8s.io, quay.io) plus one
# per-project vanity front — oci.external-secrets.io (external-secrets, backed by
# ghcr.io). gcr.io is not used. mariadb-operator 26.x pulls its operator image
# from ghcr.io and the MariaDB, MaxScale and exporter images from docker.io; the
# docker-registry*.mariadb.com hosts of the 0.x charts are gone.
# A registry NOT listed here simply pulls from its origin (uncached), so extend
# this list if a future component introduces another host.
REGISTRY_CACHE_UPSTREAMS=(
  "docker.io|https://registry-1.docker.io|dockerio"
  "ghcr.io|https://ghcr.io|ghcr"
  "registry.k8s.io|https://registry.k8s.io|k8s"
  "quay.io|https://quay.io|quay"
  "oci.external-secrets.io|https://oci.external-secrets.io|eso"
)

# Gates the opt-in c5c3 ControlPlane bring-up. When true, deploy-infra
# does NOT create the shared MariaDB/Memcached CRs — the c5c3 ControlPlane
# provisions them in managed mode — and the c5c3-operator, K-ORC, and
# keystone-operator are deployed (not suspended) so a ControlPlane CR can
# reconcile the full chain end-to-end. The CR itself is NOT applied by default:
# the ControlPlane Quick Start has the user create and apply it by hand (just as
# the per-service Quick Start applies the Keystone CR), so deploy-infra only
# brings up the operator stack. Defaults to false so the default Quick Start and
# the keystone E2E path are unchanged.
WITH_CONTROLPLANE="${WITH_CONTROLPLANE:-false}"

# Companion to WITH_CONTROLPLANE: when both are true, deploy-infra also applies
# the bundled ControlPlane CR (deploy/overlays/kind/controlplane) automatically — the old
# all-in-one behaviour, kept for demos and automation. Defaults to false so the
# Quick Start's manual `kubectl apply` step is the norm. Ignored unless
# WITH_CONTROLPLANE=true. Refused in preflight_checks under INFRA_ONLY=true,
# whose cluster runs no operator to admit the CR.
WITH_CONTROLPLANE_CR="${WITH_CONTROLPLANE_CR:-false}"

# Name of the ControlPlane CR brought up under WITH_CONTROLPLANE=true. The
# c5c3-operator projects its Keystone Service as "{CONTROLPLANE_NAME}-keystone",
# and the per-CR Model B admin-password bootstrap path is derived from it.
# Keep this in lockstep with metadata.name of the CR you apply (by hand, or the
# bundled one under WITH_CONTROLPLANE_CR=true, which is renamed to match). Defaults
# to "controlplane". Ignored unless WITH_CONTROLPLANE=true.
CONTROLPLANE_NAME="${CONTROLPLANE_NAME:-controlplane}"

# Selects HOW the ControlPlane operator stack (keystone-operator, K-ORC,
# c5c3-operator) is provided under WITH_CONTROLPLANE=true:
#   flux     — the default: deploy the published c5c3-operator chart and the
#              K-ORC Flux GitRepository/Kustomization. Step 3 resumes the nine
#              service operators and k-orc, and the WITH_CONTROLPLANE step
#              resumes the c5c3-operator once k-orc is Ready.
#   external — the operators are deployed OUT OF BAND (e.g. the e2e-controlplane
#              CI job installs keystone-operator + c5c3-operator as local dev
#              images via hack/ci-deploy-operator.sh and K-ORC via
#              hack/ci-deploy-korc.sh). deploy-infra then only prepares the
#              shared prerequisites (TLS issuers, OpenBao + per-CR seeding, ESO
#              store) and SUSPENDS the Flux ControlPlane stack so it does not
#              fight the dev operators or block on the GHCR-published chart.
# Ignored unless WITH_CONTROLPLANE=true.
CONTROLPLANE_OPERATORS="${CONTROLPLANE_OPERATORS:-flux}"

# Footprint of the ControlPlane-projected backing services. On the
# WITH_CONTROLPLANE path the c5c3-operator provisions MariaDB and Memcached itself
# from the ControlPlane CR. The bundled CR names spec.sizing.profile: Minimal,
# which gives a single-instance non-Galera MariaDB on a 512Mi volume and a single
# Memcached pod (Standard's 3 replicas spin up a 3-node Galera cluster plus 3
# Memcached pods and OOM-kill a laptop-sized kind). Each knob, when set, pins its
# field in spec.infrastructure.{database,cache} of the bundled CR before it is
# applied (WITH_CONTROLPLANE_CR=true); unset leaves the field to the profile.
#   CONTROLPLANE_DB_REPLICAS=3     — Galera HA cluster (2 is rejected by the c5c3
#                                    validating webhook: Galera needs a quorum).
#                                    A count above 1 also sets
#                                    spec.sizing.database.antiAffinity: Preferred,
#                                    since kind has fewer schedulable nodes than
#                                    members and Required leaves the rest Pending.
#   CONTROLPLANE_CACHE_REPLICAS=N  — N Memcached pods.
#   CONTROLPLANE_DB_STORAGE=100Gi  — per-replica MariaDB volume size. Must be a
#                                    Kubernetes quantity in Mi/Gi/Ti.
# database.replicas AND database.storageSize are IMMUTABLE after the ControlPlane CR
# is created, so change them on a fresh environment (teardown-infra first);
# cache.replicas is reconciled live.
# Ignored unless WITH_CONTROLPLANE=true and WITH_CONTROLPLANE_CR=true.
CONTROLPLANE_DB_REPLICAS="${CONTROLPLANE_DB_REPLICAS:-}"
CONTROLPLANE_CACHE_REPLICAS="${CONTROLPLANE_CACHE_REPLICAS:-}"
CONTROLPLANE_DB_STORAGE="${CONTROLPLANE_DB_STORAGE:-}"

# Marks this cluster as one that runs third-party infrastructure only: MariaDB,
# Memcached, OpenBao, ESO, cert-manager and the rest of the stack, but no CobaltCore OpenStack
# operator pod. That is the target-cluster half of the two-cluster devstack — the
# operators live on the management cluster (hack/deploy-mgmt-cluster.sh) and
# project their children onto this one through a registered kubeconfig.
#
# The c5c3-operator HelmRelease is suspended and its Deployment scaled to zero on
# EVERY branch of the ControlPlane block below, including the WITH_CONTROLPLANE
# ones that would otherwise deploy it. The scale is what the suspend cannot do on
# a re-used cluster: a HelmRelease suspended after the chart installed leaves the
# Deployment running, and a second operator reconciling the CRs this cluster
# receives is exactly what the split exists to prevent. The service-operator
# HelmReleases are already suspended by the kind base overlay on the default
# path. Defaults to false so a single-cluster deploy is unchanged.
INFRA_ONLY="${INFRA_ONLY:-false}"

# Selects the external-cluster mode: deploy onto whatever cluster the current
# kubeconfig context points at (KUBECONFIG or ~/.kube/config, as kubectl
# resolves it) instead of a kind cluster this script creates. The script never
# switches contexts. Docker and kind are not needed; the five kind-bound opt-ins
# (WITH_VPA, WITH_METRICS_SERVER, WITH_REGISTRY_CACHE, WITH_OVN_KERNEL_MODULES,
# WITH_FRR_K8S)
# are refused in preflight_checks, WITH_NFS=true is accepted only for an overlay
# with an nfs/ kustomization, WITH_CHAOS_MESH=true only for one with a
# chaos-mesh/ kustomization, WITH_DIZZY=true only for one with a dizzy/
# kustomization, WITH_PROMETHEUS=true only for one with a prometheus/
# kustomization and WITH_CEPH=true, which the kind mode refuses, only for one
# with a ceph/ and a ceph/cluster/ kustomization; the cluster is checked for a
# default
# StorageClass, no node-local-dns, a Ready node and, under WITH_NFS=true, a
# foreign NFS CSIDriver and the node network, otherwise for the NFS CSIDriver
# the Cinder backends of the overlay's ControlPlane mount, before anything is
# applied (check_external_cluster), and the Gateway is published as
# EXTERNAL_LOADBALANCER and PUBLIC_SOURCE_RANGES below describe. Defaults to
# false; any value other than `true` keeps the kind mode.
EXTERNAL_CLUSTER="${EXTERNAL_CLUSTER:-false}"

# The overlay root the external-cluster mode applies: its base/ in Step 3 and its
# infrastructure/ in Step 5, in place of deploy/overlays/kind/base and
# deploy/overlays/kind/infrastructure. A relative path resolves against REPO_ROOT. The
# default is the metal-stack lab overlay; a later lab adds a sibling directory
# and sets this. An overlay may also carry a controlplane/ kustomization, which
# this script never applies and the WITH_CONTROLPLANE=true completion hint
# names. Preflight renders it to check that its one ControlPlane is
# openstack/CONTROLPLANE_NAME, unless WITH_NFS=true puts no Cinder backend on
# the in-cluster NFS server nfs-server.openstack, and unless WITH_CEPH=true
# puts no Cinder backend or backup target on a monitor of the lab Ceph in
# rook-ceph; without WITH_NFS=true Step 1 also checks the cluster for the NFS
# CSI driver the other NFS backends mount. An overlay may carry an nfs/ kustomization too, which Step 3 applies
# under WITH_NFS=true in place of deploy/overlays/kind/nfs. It has to render the
# Deployment nfs-server and the DaemonSet nfs-client-modules in openstack and
# the HelmRelease csi-driver-nfs in kube-system, the three names this script
# waits for. Beside it nfs/ may ship client-policy.yaml, a NetworkPolicy
# template outside the kustomization: Step 3 applies it before nfs/, with the
# node network Step 1 read from Gardener's ConfigMap kube-system/shoot-info in
# place of its placeholder NODE_NETWORK. An overlay may carry a chaos-mesh/
# kustomization as well, which Step 3 applies under WITH_CHAOS_MESH=true in
# place of deploy/overlays/kind/chaos-mesh. It has to render the DaemonSet
# chaos-mesh-modules and the HelmRelease chaos-mesh in chaos-mesh, the two
# names this script waits for. An overlay may carry a dizzy/ kustomization too,
# which Step 3 applies under WITH_DIZZY=true in place of deploy/overlays/kind/dizzy. It
# has to render the HelmReleases dizzy-victoria-metrics and dizzy-grafana in
# dizzy, the two names this script waits for and make teardown-infra deletes,
# and it takes its dashboards from deploy/bases/dizzy/dashboards/, which Step 3
# stages. An overlay may carry a prometheus/ kustomization as well, which Step 3
# applies under WITH_PROMETHEUS=true in place of deploy/overlays/kind/prometheus. It has
# to render the HelmRelease kube-prometheus-stack in monitoring, the name this
# script waits for and make teardown-infra deletes, and it takes the Keystone
# dashboard from deploy/bases/prometheus/keystone-operator.json, which Step 3
# stages. An overlay may carry a ceph/ and a ceph/cluster/ kustomization too,
# which Steps 3 and 5 apply under WITH_CEPH=true; neither has a kind
# counterpart. ceph/ has to render the HelmRelease rook-ceph in rook-ceph, the
# name Phase 3 waits for, and the ceph.rook.io CRDs through its chart.
# ceph/cluster/ has to render the CephCluster rook-ceph in rook-ceph with its
# device set first under spec.storage.storageClassDeviceSets, the SecretStore
# openbao-ceph-store in rook-ceph and in openstack, the PushSecrets
# ceph-client-cinder and ceph-client-cinder-backup in rook-ceph and the
# ExternalSecrets of the same names in openstack, the objects
# wait_for_ceph_cluster and sync_ceph_client_keys read. Read only under
# EXTERNAL_CLUSTER=true.
EXTERNAL_OVERLAY="${EXTERNAL_OVERLAY:-deploy/overlays/metal-stack}"

# How the external-cluster mode publishes the Gateway openstack-gw; read only
# under EXTERNAL_CLUSTER=true. With true, the default, the overlay's EnvoyProxy
# envoy-public stays a Service of type LoadBalancer, and Step 5 waits for the
# address the cluster's load balancer gives it. The Gateway's hostnames are
# then <service>.<a-b-c-d>.nip.io, for that address with its dots turned into
# dashes, which the public nip.io DNS resolves to it from anywhere, and the
# Gateway answers on <address>:443. Any other value makes the Service a
# ClusterIP Service, for a cluster that hands out no address: the hostnames
# are then <service>.127-0-0-1.nip.io, reached through a port-forward on local
# port 443, which takes root on the workstation. Under EXTERNAL_CLUSTER=true
# the overlay's infrastructure/ has to render the EnvoyProxy envoy-public in
# envoy-gateway-system and carry gateway-certificate.yaml, the template of the
# Gateway's Certificate with the placeholder PUBLIC_SUFFIX, which Step 5
# applies once it knows the suffix (configure_public_gateway).
EXTERNAL_LOADBALANCER="${EXTERNAL_LOADBALANCER:-true}"

# The sources the Gateway admits under EXTERNAL_CLUSTER=true
# EXTERNAL_LOADBALANCER=true: IPv4 CIDRs, separated by commas or blanks, which
# Step 5 sets as the proxy Service's loadBalancerSourceRanges. Empty, the
# default, admits every source, and the completion banner says so. kube-proxy
# applies the ranges to pods that dial the address as well, so Step 1 adds the
# pod and node networks of the Gardener ConfigMap kube-system/shoot-info and
# refuses a cluster without it (resolve_public_source_ranges). Refused
# anywhere else.
PUBLIC_SOURCE_RANGES="${PUBLIC_SOURCE_RANGES:-}"

# Derived from the knobs above, not overridable. OVERLAY_ROOT is the directory
# whose base/ and infrastructure/ Steps 3 and 5 apply. PUBLIC_PORT is the port
# the Gateway's hostnames are reached on: the kind host port in kind mode, 443
# in external mode, on the load balancer's address or at the local end of the
# port-forward. PUBLIC_SUFFIX is the domain of those hostnames,
# 127-0-0-1.nip.io in kind mode; in external mode Step 5 sets it from the
# Gateway's address (configure_public_gateway).
if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
  case "${EXTERNAL_OVERLAY}" in
    /*) OVERLAY_ROOT="${EXTERNAL_OVERLAY}" ;;
    *) OVERLAY_ROOT="${REPO_ROOT}/${EXTERNAL_OVERLAY}" ;;
  esac
  PUBLIC_PORT="443"
else
  OVERLAY_ROOT="${REPO_ROOT}/deploy/overlays/kind"
  PUBLIC_PORT="${KIND_HOST_PORT}"
fi
# The base already owns monitoring. The built-in kind addon must not reapply
# the standalone Namespace. External overlays retain their prometheus/ contract.
PROMETHEUS_OVERLAY_ROOT="${OVERLAY_ROOT}/prometheus"
if [[ "${EXTERNAL_CLUSTER}" != "true" ]]; then
  PROMETHEUS_OVERLAY_ROOT="${OVERLAY_ROOT}/prometheus-managed"
fi
PUBLIC_SUFFIX="127-0-0-1.nip.io"
# Set in Step 1 under PUBLIC_SOURCE_RANGES (resolve_public_source_ranges).
PUBLIC_SOURCE_RANGES_RESOLVED=""
# Set in Step 5 in external mode to the <namespace>/<name> of the Gateway's
# Certificate (apply_gateway_certificate).
GATEWAY_CERTIFICATE="openstack/openstack-gw-tls"

# Gateway API CRD release installed before the keystone-operator HelmRelease so
# the operator's HTTPRoute watch has a registered kind at startup.
# Keep aligned with sigs.k8s.io/gateway-api in the operator go.mod files (they
# all pin the same version): a CRD bundle OLDER than the compiled-in types
# still registers the kind, but the API server silently PRUNES the fields the
# bundle's schema does not know — v1.1.0 predates HTTPRoute
# spec.rules[].timeouts, so a rendered timeouts stanza vanished on apply.
# A live bundle whose version differs from this pin is upgraded in place by
# install_gateway_api_crds(), so a re-used cluster converges without a teardown.
# When bumping this, re-check the gwapi_crds presence list in
# install_gateway_api_crds(): it enumerates the standard-channel CRD names of
# this bundle, and a release that adds a CRD needs the new name added there —
# otherwise the presence check passes on the old set and skips the install.
GATEWAY_API_VERSION="${GATEWAY_API_VERSION:-v1.6.3}"
GATEWAY_API_CRDS_URL="${GATEWAY_API_CRDS_URL:-https://github.com/kubernetes-sigs/gateway-api/releases/download/${GATEWAY_API_VERSION}/standard-install.yaml}"

# Envoy Gateway CRD release asset, applied right after the Gateway API bundle.
# The envoy-gateway HelmRelease (deploy/bases/devstack/base/envoy-gateway.yaml) runs with
# crds.enabled=false: the chart's bundled CRD copy carries the Gateway API
# EXPERIMENTAL channel, which the standard bundle's safe-upgrades
# ValidatingAdmissionPolicy refuses on top of GATEWAY_API_VERSION. The upstream
# gateway-crds-helm chart cannot deliver the gateway.envoyproxy.io group either
# (its release Secret exceeds the 1Mi limit), so this script owns the group
# through the release's plain CRD asset — see the CRD-ownership decision in
# deploy/bases/devstack/base/envoy-gateway.yaml. Keep the pin inside the chart's SemVer
# range there; Renovate bumps both through the same envoy-gateway group.
ENVOY_GATEWAY_VERSION="${ENVOY_GATEWAY_VERSION:-v1.9.3}"
ENVOY_GATEWAY_CRDS_URL="${ENVOY_GATEWAY_CRDS_URL:-https://github.com/envoyproxy/gateway/releases/download/${ENVOY_GATEWAY_VERSION}/envoy-gateway-crds.yaml}"

# flux-operator release applied in Step 2 before the FluxInstance CR is created
# Kept as a script-local constant so Renovate can bump it
# via renovate.json custom managers.
FLUX_OPERATOR_VERSION="v0.61.0"

# OpenBao init parameters (match deploy/bases/shared-openbao/bootstrap/init-unseal.sh)
KEY_SHARES=5
KEY_THRESHOLD=3
# OPENBAO_NAMESPACE is the namespace the OpenBao server runs in. The bootstrap
# scripts (deploy/bases/shared-openbao/bootstrap/) resolve the same OPENBAO_NAMESPACE env var
# in common.sh (same 'shared-services' default), so setting it once configures
# both layers — the export below propagates it to the child scripts. The generic
# NAMESPACE env var is deliberately NOT honored: chainsaw injects
# NAMESPACE=<ephemeral test namespace> into every e2e script step, which must
# not redirect where the bootstrap scripts exec their bao commands.
OPENBAO_NAMESPACE="${OPENBAO_NAMESPACE:-shared-services}"
export OPENBAO_NAMESPACE
BAO_ADDR="${BAO_ADDR:-https://127.0.0.1:8200}"
VAULT_CACERT="${VAULT_CACERT:-/openbao/tls/ca.crt}"
VAULT_CLIENT_CERT="${VAULT_CLIENT_CERT:-/openbao/client-tls/tls.crt}"
VAULT_CLIENT_KEY="${VAULT_CLIENT_KEY:-/openbao/client-tls/tls.key}"
SECRET_NAME="openbao-init-keys"

# ---------------------------------------------------------------------------
# log — Print a timestamped log message (ISO 8601 UTC).
# Matches the pattern from deploy/bases/shared-openbao/bootstrap/common.sh.
# ---------------------------------------------------------------------------
log() {
  echo "[$(date -u '+%Y-%m-%dT%H:%M:%SZ')] $*"
}

# ---------------------------------------------------------------------------
# require_mikefarah_yq — Exit 1 unless the yq on PATH is mikefarah/yq v4.40.1
# or newer.
#
# The probe uses what this script needs of it: strenv, the -r shorthand
# (v4.25.3) and tonumber (v4.40.1). An older v4 lacks the latter two, and Debian
# and PyPI ship a jq wrapper under the same name that knows neither strenv nor
# `yq -i`. Either would fail at the first expression that uses one, after the
# cluster and part of the stack already exist. Call it once `yq` is known to be
# on PATH.
# ---------------------------------------------------------------------------
require_mikefarah_yq() {
  if [[ "$(YQ_PROBE=1 yq -n -r 'strenv(YQ_PROBE) | tonumber' 2>/dev/null)" == "1" ]]; then
    return 0
  fi
  local yq_version
  yq_version="$(yq --version 2>&1)" || true
  log "ERROR: 'yq' on PATH is not mikefarah/yq v4.40.1 or newer (yq --version: ${yq_version%%$'\n'*})."
  log "       Install a current release from https://github.com/mikefarah/yq; the yq package of Debian and PyPI is a jq wrapper with another expression language."
  exit 1
}

# ---------------------------------------------------------------------------
# wait_for_helmreleases — Wait until all HelmReleases show Ready=True.
#
# Polls every 10 seconds up to HELMRELEASE_TIMEOUT. Checks that every
# HelmRelease across all namespaces has condition Ready with status True.
#
# Each argument is either a bare HelmRelease name — the namespace is then
# resolved by an all-namespaces lookup — or an explicit 'namespace/name'.
# Qualify an entry whenever the same name can legitimately exist twice at once:
# ALLOW_PRE_RELOCATION=true does exactly that for 'openbao', which then runs in
# both the retired openbao-system and the new shared-services. A bare lookup
# returns BOTH namespaces, and every poll would query the two-line result as a
# single namespace, fail RFC-1123 validation, and wait out the full timeout
# before aborting a deploy that has already applied half the new stack. An
# unqualified name that resolves to more than one namespace therefore fails
# immediately, naming the namespaces, rather than deadlocking.
# ---------------------------------------------------------------------------
wait_for_helmreleases() {
  local timeout="$1"
  shift
  local releases=("$@")
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for HelmReleases to become Ready: ${releases[*]}"

  while true; do
    local all_ready=true

    for entry in "${releases[@]}"; do
      local release="${entry##*/}"
      local ns
      if [[ "${entry}" == */* ]]; then
        ns="${entry%/*}"
      else
        # Find the namespace for this HelmRelease
        ns=$(kubectl get helmrelease --all-namespaces -o json 2>/dev/null \
          | jq -r --arg name "${release}" '.items[] | select(.metadata.name == $name) | .metadata.namespace' 2>/dev/null) || true

        if [[ $(grep -c . <<<"${ns}" | tr -d ' ') -gt 1 ]]; then
          log "ERROR: HelmRelease '${release}' exists in more than one namespace:"
          log "         ${ns//$'\n'/, }"
          log "       Waiting on the bare name cannot pick one. Pass the release as"
          log "       'namespace/${release}', or delete the retired copy."
          exit 1
        fi
      fi

      if [[ -z "${ns}" ]]; then
        log "  HelmRelease '${release}' not found yet."
        all_ready=false
        continue
      fi

      # One GET per release and poll: the status, reason and message below are
      # read from the same object.
      local hr_json ready_status
      hr_json=$(kubectl get helmrelease "${release}" -n "${ns}" -o json 2>/dev/null) || true
      ready_status=$(jq -r '.status.conditions[]? | select(.type == "Ready") | .status' <<<"${hr_json}" 2>/dev/null) || true

      if [[ "${ready_status}" != "True" ]]; then
        local reason message
        reason=$(jq -r '.status.conditions[]? | select(.type == "Ready") | .reason // "Pending"' <<<"${hr_json}" 2>/dev/null) || true
        message=$(jq -r '.status.conditions[]? | select(.type == "Ready") | .message // ""' <<<"${hr_json}" 2>/dev/null) || true
        log "  HelmRelease '${release}' in namespace '${ns}' is not Ready yet (reason: ${reason:-Pending})."
        if [[ -n "${message}" ]]; then
          log "    ${message}"
        fi
        all_ready=false
      fi
    done

    if [[ "${all_ready}" == "true" ]]; then
      log "All HelmReleases are Ready."
      return 0
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for HelmReleases after ${timeout}s."
      log "HelmRelease status:"
      kubectl get helmrelease --all-namespaces 2>/dev/null || true
      exit 1
    fi

    sleep 10
  done
}

# ---------------------------------------------------------------------------
# dump_pod_logs — Print the logs of every pod in a namespace, for the
# diagnostics of a wait that timed out.
#
# `--since=10m` keeps the dump focused on the most recent failure window. On
# long-running timeouts the default --tail=200 may already have rolled past
# the relevant crash frame; the time filter bounds the output to a
# meaningful post-mortem window.
#
# Arguments:
#   $1 — namespace
# ---------------------------------------------------------------------------
dump_pod_logs() {
  local ns="$1" pods pod
  log "${ns} pod logs (last 10m, tail 200):"
  pods=$(kubectl get pods -n "${ns}" -o jsonpath='{.items[*].metadata.name}' 2>/dev/null) || true
  for pod in ${pods}; do
    log "--- logs for pod ${pod} ---"
    kubectl logs "${pod}" -n "${ns}" --all-containers=true --since=10m --tail=200 2>/dev/null || true
  done
}

# ---------------------------------------------------------------------------
# wait_for_cert_manager_webhook — Wait until the cert-manager webhook admits
# a request.
#
# On an install, HelmRelease/cert-manager Ready includes the chart's
# startup API check, which deploy/bases/operators/releases/cert-manager.yaml
# enables: its post-install Job waits for the admission path that the
# first ClusterIssuer create takes, and helm-controller waits for the Job.
# An upgrade runs no post-install hook, so there, and with the check off,
# Ready means only that the chart's Deployments rolled out: the webhook
# pod opens its TLS listener after the readiness probe passes, and
# cainjector copies the serving CA into the cert-manager-webhook
# Validating/MutatingWebhookConfigurations on its own reconcile pass.
# Until both have happened the apiserver answers
#   failed calling webhook "webhook.cert-manager.io": ... connection refused
#   failed calling webhook "webhook.cert-manager.io": ... x509: certificate
#     signed by unknown authority
# and a plain `kubectl apply` aborts a deploy that would have succeeded a
# few seconds later (e2e-operator/neutron in run 33166067165 hit the x509
# variant in the same second the HelmRelease turned Ready). The probe stays
# as this script's own gate in front of the Phase 2 applies for those two
# cases.
#
# Polls every 5s up to the supplied timeout with a server-side dry-run of
# the supplied manifest: the apiserver runs the full admission chain for a
# dry-run, so a success proves the webhook is dialable and its caBundle
# matches the serving certificate, without creating anything. On timeout,
# reports whether the caBundles are injected, lists the cert-manager pods
# and dumps their logs, then exits 1 — the diagnostic shape of
# wait_for_gateway_programmed.
#
# Arguments:
#   $1 — manifest of a cert-manager kind to dry-run (cluster-issuer.yaml)
#   $2 — timeout in seconds
# ---------------------------------------------------------------------------
wait_for_cert_manager_webhook() {
  local manifest="$1"
  local timeout="$2"
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for the cert-manager webhook to admit a server-side dry-run of $(basename "${manifest}")..."

  while true; do
    local err
    if err=$(kubectl apply --dry-run=server -f "${manifest}" 2>&1 >/dev/null); then
      log "cert-manager webhook admits requests."
      return 0
    fi
    log "  cert-manager webhook is not admitting yet."
    log "    ${err}"

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for the cert-manager webhook after ${timeout}s."
      log "Webhook configurations:"
      local cfg bundle
      for cfg in validatingwebhookconfiguration/cert-manager-webhook mutatingwebhookconfiguration/cert-manager-webhook; do
        bundle=$(kubectl get "${cfg}" -o jsonpath='{.webhooks[0].clientConfig.caBundle}' 2>/dev/null) || true
        if [[ -n "${bundle}" ]]; then
          log "  ${cfg}: caBundle injected (${#bundle} bytes)"
        else
          log "  ${cfg}: caBundle missing"
        fi
      done
      log "cert-manager pods:"
      kubectl get pods -n cert-manager -o wide 2>/dev/null || true
      dump_pod_logs cert-manager
      exit 1
    fi

    sleep 5
  done
}

# ---------------------------------------------------------------------------
# wait_for_controlplane_admission — Wait until the API server admits a
# server-side dry-run of the ControlPlane manifests.
#
# The operator HelmReleases turn Ready while their charts' CRDs register and
# their webhook listeners start. The c5c3-operator and the ovn-operator
# register their webhooks with failurePolicy: Fail, so until both answer, the
# first apply of an OVNCentral or a ControlPlane fails with
#   no matches for kind "OVNCentral" in version "ovn.openstack.c5c3.io/v1alpha1"
#   failed calling webhook "mcontrolplane.kb.io": ... connection refused
# The apiserver runs the full admission chain for a dry-run without creating
# anything, so an admitted dry-run proves the CRDs are registered and both
# webhooks answer.
#
# A denial proves the same and ends the wait too. The ControlPlane webhook
# denies a second ControlPlane in a namespace and an update to an immutable
# field, so on a re-run against a cluster whose live CR differs from the
# manifest, a denial is the permanent answer. kubectl's stderr is read as
# records: a record opens at a line that begins with "Error", "error" or
# "The ", and the Warning: lines before the first record belong to none. A
# record is a denial when it holds "denied the request" or has reason
# Invalid, which kubectl prints as "The <kind> "<name>" is invalid" when it
# is the only error and as "Error from server (Invalid): ..." beside
# another. The CRD's schema and CEL validation print the same two shapes;
# they run after the mutating webhook, so they prove an answer as well.
# The wait ends only when every record is a denial; any other record (a
# missing kind, an unreachable webhook, a refused connection) is retried.
#
# Polls every 5s up to the supplied timeout. On timeout, prints the
# c5c3-operator and ovn-operator HelmReleases, their pods and pod logs, then
# exits 1.
#
# Arguments:
#   $1 — timeout in seconds
#   $2..N — manifest files to dry-run (at least one)
# ---------------------------------------------------------------------------
wait_for_controlplane_admission() {
  local timeout="$1"
  shift
  if [[ $# -eq 0 ]]; then
    log "ERROR: wait_for_controlplane_admission needs at least one manifest."
    exit 1
  fi
  local manifests=("$@")
  local file_args=()
  local manifest
  for manifest in "${manifests[@]}"; do
    file_args+=(-f "${manifest}")
  done
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for the API server to admit a server-side dry-run of the ControlPlane manifests: ${manifests[*]}"

  while true; do
    local err line
    if err=$(kubectl apply --dry-run=server "${file_args[@]}" 2>&1 >/dev/null); then
      log "The cluster admits the ControlPlane manifests."
      return 0
    fi
    if awk '
      /^(Error|error|The )/ {
        if (open) { records++; if (denied) denials++ }
        open = 1
        denied = ($0 ~ /^The .+ is invalid/ || $0 ~ /^Error from server \(Invalid\)/)
      }
      open && index($0, "denied the request") { denied = 1 }
      END {
        if (open) { records++; if (denied) denials++ }
        exit !(records > 0 && denials == records)
      }
    ' <<<"${err}"; then
      log "The admission webhooks answer; the dry-run was denied:"
      while IFS= read -r line; do log "  ${line}"; done <<<"${err}"
      return 0
    fi
    log "  The cluster is not admitting the ControlPlane manifests yet."
    while IFS= read -r line; do log "    ${line}"; done <<<"${err}"

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out after ${timeout}s waiting for the cluster to admit the ControlPlane manifests."
      log "Operator HelmReleases:"
      kubectl get helmrelease -n c5c3-system c5c3-operator 2>/dev/null || true
      kubectl get helmrelease -n ovn-system ovn-operator 2>/dev/null || true
      local ns
      for ns in c5c3-system ovn-system; do
        log "Pods in ${ns}:"
        kubectl get pods -n "${ns}" -o wide 2>/dev/null || true
        dump_pod_logs "${ns}"
      done
      exit 1
    fi

    sleep 5
  done
}

# ---------------------------------------------------------------------------
# wait_for_fluxinstance — Wait until FluxInstance/flux is Ready.
#
# Polls every 10s up to HELMRELEASE_TIMEOUT for
# `.status.conditions[type=Ready].status == True` on FluxInstance/flux in
# flux-system. On timeout, dumps `kubectl describe fluxinstance/flux` and
# `kubectl get fluxreport/flux -o yaml` for diagnostics, then exits 1.
# ---------------------------------------------------------------------------
wait_for_fluxinstance() {
  local timeout="${1:-${HELMRELEASE_TIMEOUT}}"
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for FluxInstance/flux to become Ready..."

  while true; do
    local ready_status
    ready_status=$(kubectl get fluxinstance/flux -n flux-system -o json 2>/dev/null \
      | jq -r '.status.conditions[]? | select(.type == "Ready") | .status' 2>/dev/null) || true

    if [[ "${ready_status}" == "True" ]]; then
      log "FluxInstance/flux is Ready."
      return 0
    fi

    local reason message
    reason=$(kubectl get fluxinstance/flux -n flux-system -o json 2>/dev/null \
      | jq -r '.status.conditions[]? | select(.type == "Ready") | .reason // "Pending"' 2>/dev/null) || true
    message=$(kubectl get fluxinstance/flux -n flux-system -o json 2>/dev/null \
      | jq -r '.status.conditions[]? | select(.type == "Ready") | .message // ""' 2>/dev/null) || true
    log "  FluxInstance/flux is not Ready yet (reason: ${reason:-Pending})."
    if [[ -n "${message}" ]]; then
      log "    ${message}"
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for FluxInstance/flux after ${timeout}s."
      log "FluxInstance description:"
      kubectl describe fluxinstance/flux -n flux-system 2>/dev/null || true
      log "FluxReport:"
      kubectl get fluxreport/flux -n flux-system -o yaml 2>/dev/null || true
      exit 1
    fi

    sleep 10
  done
}

# ---------------------------------------------------------------------------
# reconcile_helmrepository_sources — Force a reconcile of every Flux chart
# source in flux-system by annotating with reconcile.fluxcd.io/requestedAt —
# the kubectl-only equivalent of `flux reconcile source helm` / `... source oci`.
#
# Both source kinds are covered. Most charts ride a HelmRepository, but a chart
# pinned by artifact digest rather than by version is an OCIRepository
# (openbao-operator), and it is hard-gated by wait_for_helmreleases below.
# Leaving it out would let a failed first registry fetch sit out the source's
# 1h interval while the release wait runs into its timeout.
#
# A no-op when no such sources exist (the for-loop body simply does not run).
# Each annotate failure is tolerated (`|| true`) so a transient API error on
# one source does not abort the whole bootstrap.
# ---------------------------------------------------------------------------
reconcile_helmrepository_sources() {
  log "Reconciling Flux chart sources..."
  local kind names name
  for kind in helmrepository ocirepository; do
    names=$(kubectl get "${kind}" -n flux-system -o jsonpath='{.items[*].metadata.name}' 2>/dev/null) || true
    for name in ${names}; do
      kubectl annotate "${kind}/${name}" \
        "reconcile.fluxcd.io/requestedAt=$(date +%s%N)" \
        --overwrite -n flux-system || true
    done
  done
}

# ---------------------------------------------------------------------------
# wait_for_gateway_programmed — Wait for a Gateway CR to report Programmed=True
#
# Polls every 10s up to the supplied timeout for
# `.status.conditions[type=Programmed].status == True` on the named Gateway.
# On timeout, dumps `kubectl describe gateway/<name>` and the logs of every
# pod in the envoy-gateway-system namespace, then exits 1. This matches the
# diagnostic shape of wait_for_fluxinstance for consistency.
#
# Arguments:
#   $1 — gateway name (e.g., openstack-gw)
#   $2 — namespace (e.g., openstack)
#   $3 — timeout in seconds
# ---------------------------------------------------------------------------
wait_for_gateway_programmed() {
  local name="$1"
  local namespace="$2"
  local timeout="$3"
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for Gateway/${name} in namespace '${namespace}' to report Programmed=True..."

  while true; do
    local programmed_status
    programmed_status=$(kubectl get gateway/"${name}" -n "${namespace}" -o json 2>/dev/null \
      | jq -r '.status.conditions[]? | select(.type == "Programmed") | .status' 2>/dev/null) || true

    if [[ "${programmed_status}" == "True" ]]; then
      log "Gateway/${name} is Programmed."
      return 0
    fi

    local reason message
    reason=$(kubectl get gateway/"${name}" -n "${namespace}" -o json 2>/dev/null \
      | jq -r '.status.conditions[]? | select(.type == "Programmed") | .reason // "Pending"' 2>/dev/null) || true
    message=$(kubectl get gateway/"${name}" -n "${namespace}" -o json 2>/dev/null \
      | jq -r '.status.conditions[]? | select(.type == "Programmed") | .message // ""' 2>/dev/null) || true
    log "  Gateway/${name} is not Programmed yet (reason: ${reason:-Pending})."
    if [[ -n "${message}" ]]; then
      log "    ${message}"
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for Gateway/${name} after ${timeout}s."
      log "Gateway description:"
      kubectl describe gateway/"${name}" -n "${namespace}" 2>/dev/null || true
      dump_pod_logs envoy-gateway-system
      exit 1
    fi

    sleep 10
  done
}

# ---------------------------------------------------------------------------
# render_envoy_proxy — Filter a rendered manifest stream from stdin to stdout,
# setting the Service of the EnvoyProxy envoy-public as the external-cluster
# mode asks: type ClusterIP without externalTrafficPolicy under
# EXTERNAL_LOADBALANCER other than true (a ClusterIP Service refuses the
# field), the loadBalancerSourceRanges of PUBLIC_SOURCE_RANGES_RESOLVED under
# PUBLIC_SOURCE_RANGES. Every other document passes unchanged, and the kind
# mode, whose render has no envoy-public, passes the stream through untouched.
# Step 5 pipes the overlay's infrastructure/ through it.
# ---------------------------------------------------------------------------
render_envoy_proxy() {
  if [[ "${EXTERNAL_CLUSTER}" != "true" ]]; then
    cat
    return
  fi
  local select='select(.kind == "EnvoyProxy" and .metadata.name == "envoy-public")'
  local service='.spec.provider.kubernetes.envoyService'
  if [[ "${EXTERNAL_LOADBALANCER}" != "true" ]]; then
    yq eval "(${select} | ${service}.type) = \"ClusterIP\" | del(${select} | ${service}.externalTrafficPolicy)" -
  elif [[ -n "${PUBLIC_SOURCE_RANGES_RESOLVED}" ]]; then
    RANGES="${PUBLIC_SOURCE_RANGES_RESOLVED}" \
      yq eval "(${select} | ${service}.loadBalancerSourceRanges) = (strenv(RANGES) | split(\"\\n\"))" -
  else
    cat
  fi
}

# ---------------------------------------------------------------------------
# envoy_service_address — Print the address the load balancer gave the
# Gateway's proxy Service, or nothing while it has none. The Service is the one
# Envoy Gateway labels with the owning Gateway openstack-gw; a hostname in
# place of an address is printed as well and refused by the caller.
# ---------------------------------------------------------------------------
envoy_service_address() {
  kubectl -n envoy-gateway-system get svc \
    -l gateway.envoyproxy.io/owning-gateway-name=openstack-gw \
    -o jsonpath='{.items[0].status.loadBalancer.ingress[0].ip}{.items[0].status.loadBalancer.ingress[0].hostname}' \
    2>/dev/null || true
}

# ---------------------------------------------------------------------------
# apply_gateway_certificate SUFFIX — Apply the overlay's
# infrastructure/gateway-certificate.yaml with SUFFIX in place of the
# placeholder PUBLIC_SUFFIX: the Gateway's certificate for *.SUFFIX. Sets
# GATEWAY_CERTIFICATE to the applied object's <namespace>/<name>, as the API
# server returns it, and aborts when the apply fails.
# ---------------------------------------------------------------------------
apply_gateway_certificate() {
  local out rc=0
  out="$(sed "s|PUBLIC_SUFFIX|$1|g" "${OVERLAY_ROOT}/infrastructure/gateway-certificate.yaml" |
    kubectl apply -f - -o jsonpath='{.metadata.namespace}/{.metadata.name}')" || rc=$?
  if [[ ${rc} -ne 0 || "${out}" != */?* ]]; then
    log "ERROR: applying ${OVERLAY_ROOT}/infrastructure/gateway-certificate.yaml for *.$1 failed (kubectl's error is above; it printed '${out}')."
    exit 1
  fi
  GATEWAY_CERTIFICATE="${out}"
  log "Certificate ${GATEWAY_CERTIFICATE} applied for *.$1."
}

# ---------------------------------------------------------------------------
# wait_for_gateway_certificate TIMEOUT — Wait until the Certificate
# GATEWAY_CERTIFICATE, which apply_gateway_certificate set, reports Ready=True
# for its current generation. A Ready condition of the previous generation, the
# one a re-apply with a new suffix leaves until cert-manager has reissued, does
# not count. On timeout, dumps the Certificate and the CertificateRequests of
# its namespace and exits 1.
# ---------------------------------------------------------------------------
wait_for_gateway_certificate() {
  local timeout="$1"
  local namespace="${GATEWAY_CERTIFICATE%%/*}" name="${GATEWAY_CERTIFICATE#*/}"
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for Certificate/${name} in '${namespace}' to be Ready..."
  while true; do
    local ready
    ready="$(kubectl get certificate "${name}" -n "${namespace}" -o json 2>/dev/null |
      jq -r '.metadata.generation as $g | [.status.conditions[]? | select(.type == "Ready" and .status == "True" and .observedGeneration == $g)] | length' 2>/dev/null)" || true
    if [[ "${ready}" == "1" ]]; then
      log "Certificate/${name} is Ready."
      return 0
    fi
    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for Certificate/${name} in '${namespace}' after ${timeout}s."
      kubectl describe certificate "${name}" -n "${namespace}" 2>/dev/null || true
      kubectl get certificaterequest -n "${namespace}" 2>/dev/null || true
      exit 1
    fi
    sleep 5
  done
}

# ---------------------------------------------------------------------------
# configure_public_gateway — Issue the Gateway's certificate and set
# PUBLIC_SUFFIX, the domain of the Gateway's hostnames, in the external-cluster
# mode. Runs in Step 5 after the infrastructure overlay, before the Gateway
# wait.
#
# The one listener of the overlay's Gateway terminates with the Certificate of
# infrastructure/gateway-certificate.yaml, issued for *.PUBLIC_SUFFIX. Under
# EXTERNAL_LOADBALANCER=true the suffix is <a-b-c-d>.nip.io for the address of
# the proxy Service, which exists only once the listener can start. So the
# certificate is applied first for the address the Service already has, on a
# re-run, or for 127-0-0-1.nip.io, then the address is awaited for POD_TIMEOUT
# seconds, and the certificate is applied again when the suffix changed. Under
# any other EXTERNAL_LOADBALANCER the suffix is 127-0-0-1.nip.io, the end of a
# port-forward. Waits until the certificate is Ready at its last generation.
#
# When the HTTPRoute dizzy/dizzy-grafana exists, which WITH_DIZZY=true applies
# in Step 3, it also moves the route's hostname onto the suffix. A later
# re-apply of the dizzy overlay keeps it: kubectl apply leaves a field alone
# whose rendered value did not change since the last apply.
#
# Aborts when the Service gets no address in time, or a hostname in place of
# one: nip.io needs an IPv4 address.
# ---------------------------------------------------------------------------
configure_public_gateway() {
  local address="" suffix="127-0-0-1.nip.io"

  if [[ "${EXTERNAL_LOADBALANCER}" == "true" ]]; then
    address="$(envoy_service_address)"
    if [[ -n "${address}" ]] && valid_ipv4_cidr "${address}/32"; then
      suffix="${address//./-}.nip.io"
    fi
  fi
  apply_gateway_certificate "${suffix}"

  if [[ "${EXTERNAL_LOADBALANCER}" == "true" ]]; then
    local deadline=$(( $(date +%s) + POD_TIMEOUT ))
    log "Waiting up to ${POD_TIMEOUT}s for the load balancer to give the Gateway's Service an address..."
    while true; do
      address="$(envoy_service_address)"
      [[ -z "${address}" ]] || break
      if [[ $(date +%s) -ge ${deadline} ]]; then
        log "ERROR: the Gateway's Service in envoy-gateway-system got no load-balancer address within ${POD_TIMEOUT}s."
        kubectl -n envoy-gateway-system get svc -l gateway.envoyproxy.io/owning-gateway-name=openstack-gw 2>/dev/null || true
        kubectl -n envoy-gateway-system get events --field-selector involvedObject.kind=Service 2>/dev/null || true
        log "       On a cluster that hands out no address, rerun with EXTERNAL_LOADBALANCER=false"
        log "       and reach the Gateway through a port-forward on local port 443."
        exit 1
      fi
      sleep 5
    done
    if ! valid_ipv4_cidr "${address}/32"; then
      log "ERROR: the Gateway's Service got '${address}' from the load balancer, which is no"
      log "       IPv4 address; the hostnames <service>.<a-b-c-d>.nip.io need one. Rerun with"
      log "       EXTERNAL_LOADBALANCER=false."
      exit 1
    fi
    log "Gateway address     : ${address}"
    if [[ "${address//./-}.nip.io" != "${suffix}" ]]; then
      suffix="${address//./-}.nip.io"
      apply_gateway_certificate "${suffix}"
    fi
  fi

  wait_for_gateway_certificate "${POD_TIMEOUT}"
  PUBLIC_SUFFIX="${suffix}"
  log "Gateway hostnames   : <service>.${PUBLIC_SUFFIX}"

  if [[ -n "$(kubectl -n dizzy get httproute dizzy-grafana --ignore-not-found -o name 2>/dev/null)" ]]; then
    kubectl -n dizzy patch httproute dizzy-grafana --type=merge \
      -p "{\"spec\":{\"hostnames\":[\"dizzy.${PUBLIC_SUFFIX}\"]}}"
    log "HTTPRoute dizzy/dizzy-grafana moved to dizzy.${PUBLIC_SUFFIX}."
  fi
}

# ---------------------------------------------------------------------------
# wait_for_rabbitmqcluster — Wait for a RabbitmqCluster to report
# AllReplicasReady=True
#
# The RabbitMQ Cluster Operator publishes no Ready condition, so the poll
# follows AllReplicasReady, the same condition the chainsaw suites gate on.
# On timeout, dumps `kubectl describe rabbitmqcluster/<name>` and the events
# of the `<name>-server-0` pod, then exits 1. This matches the diagnostic
# shape of wait_for_gateway_programmed.
#
# Arguments:
#   $1 — RabbitmqCluster name (e.g., shared-rabbitmq)
#   $2 — namespace (e.g., openstack)
#   $3 — timeout in seconds
# ---------------------------------------------------------------------------
wait_for_rabbitmqcluster() {
  local name="$1"
  local namespace="$2"
  local timeout="$3"
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for RabbitmqCluster/${name} in namespace '${namespace}' to report AllReplicasReady=True..."

  while true; do
    local ready_status
    ready_status=$(kubectl get rabbitmqcluster/"${name}" -n "${namespace}" \
      -o "jsonpath={.status.conditions[?(@.type=='AllReplicasReady')].status}" 2>/dev/null) || true

    if [[ "${ready_status}" == "True" ]]; then
      log "RabbitmqCluster/${name} reports AllReplicasReady."
      return 0
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: RabbitmqCluster ${namespace}/${name} did not report AllReplicasReady within ${timeout}s"
      kubectl describe rabbitmqcluster/"${name}" -n "${namespace}" || true
      kubectl get events -n "${namespace}" --field-selector "involvedObject.name=${name}-server-0" || true
      exit 1
    fi

    sleep 5
  done
}

# ---------------------------------------------------------------------------
# wait_for_ceph_cluster — Wait for the lab Ceph of WITH_CEPH=true to be healthy
#
# Polls the CephCluster rook-ceph in rook-ceph every 10 seconds, bounded by
# CEPH_TIMEOUT, until its .status.phase is Ready, its .status.ceph.health is
# HEALTH_OK, and at least as many Deployments labelled app=rook-ceph-osd report
# one ready replica as the CR's first device set counts. The count is read from
# the live CR (.spec.storage.storageClassDeviceSets[0].count), so a shoot of
# another size changes the manifest and not this function. Rook removes no OSD
# when the count goes down, so more ready OSDs than counted pass. A read that
# fails, or a status without these fields, counts as not ready. On success it
# logs .status.ceph.fsid, the default rbd_secret_uuid of #1341.
#
# On timeout it prints .status.ceph.details and .status.conditions, the pods
# of rook-ceph, the last 50 lines of every rook-ceph-osd-prepare-* pod and of
# the operator, then exits 1. A device class that serves no volumeMode: Block
# claim shows here as OSD claims that stay Pending.
#
# It runs after Step 8, so the OSD preparation overlaps the OpenBao bootstrap
# of Steps 6 to 8.
# ---------------------------------------------------------------------------
wait_for_ceph_cluster() {
  local deadline=$(( $(date +%s) + CEPH_TIMEOUT ))
  local cluster osds phase health fsid count ready

  log "Waiting up to ${CEPH_TIMEOUT}s for CephCluster rook-ceph/rook-ceph to report HEALTH_OK with every OSD ready..."

  while true; do
    cluster="$(kubectl -n rook-ceph get cephcluster rook-ceph -o json 2>/dev/null)" || cluster=""
    osds="$(kubectl -n rook-ceph get deployment -l app=rook-ceph-osd -o json 2>/dev/null)" || osds=""
    phase="$(jq -r '.status.phase // empty' <<<"${cluster}" 2>/dev/null)" || phase=""
    health="$(jq -r '.status.ceph.health // empty' <<<"${cluster}" 2>/dev/null)" || health=""
    fsid="$(jq -r '.status.ceph.fsid // empty' <<<"${cluster}" 2>/dev/null)" || fsid=""
    count="$(jq -r '.spec.storage.storageClassDeviceSets[0].count // empty' <<<"${cluster}" 2>/dev/null)" || count=""
    ready="$(jq '[.items[]? | select(.status.readyReplicas == 1)] | length' <<<"${osds}" 2>/dev/null)" || ready=""
    phase="${phase:-unknown}"
    health="${health:-unknown}"
    ready="${ready:-0}"

    if [[ "${phase}" == "Ready" && "${health}" == "HEALTH_OK" && -n "${count}" ]] && (( ready >= count )); then
      log "Ceph: phase Ready, HEALTH_OK, ${ready} of ${count} OSDs ready, fsid ${fsid:-unknown}"
      return 0
    fi
    log "  Ceph: phase '${phase}', health '${health}', ${ready} of ${count:-unknown} OSDs ready."

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Ceph did not reach HEALTH_OK with ${count:-unknown} OSDs within ${CEPH_TIMEOUT}s (phase '${phase}', health '${health}', ${ready} OSDs ready)."
      log "CephCluster health details and conditions:"
      jq '{details: .status.ceph.details, conditions: .status.conditions}' <<<"${cluster}" 2>/dev/null || true
      kubectl -n rook-ceph get pods -o wide 2>/dev/null || true
      local pod
      while IFS= read -r pod; do
        [[ "${pod}" == pod/rook-ceph-osd-prepare-* ]] || continue
        log "Last 50 log lines of ${pod}:"
        kubectl -n rook-ceph logs "${pod}" --all-containers --tail=50 2>/dev/null || true
      done < <(kubectl -n rook-ceph get pods -o name 2>/dev/null || true)
      log "Last 50 log lines of deploy/rook-ceph-operator:"
      kubectl -n rook-ceph logs deploy/rook-ceph-operator --tail=50 2>/dev/null || true
      exit 1
    fi

    sleep 10
  done
}

# ---------------------------------------------------------------------------
# sync_ceph_client_keys — Hand the lab Ceph's two client keys to openstack
#
# Step 5 applies the SecretStores openbao-ceph-store in rook-ceph and in
# openstack before OpenBao is initialised (Step 7) and before setup-auth.sh has
# written the roles push-ceph-keys and read-ceph-keys, so ESO's first
# validation of both stores failed and backed off, as it does for the cluster
# store after Step 7. The PushSecrets ceph-client-cinder and
# ceph-client-cinder-backup had no source Secret until the CephClients
# reconciled. Called after wait_for_ceph_cluster, this forces both stores to
# re-validate and waits for them (POD_TIMEOUT), forces both PushSecrets to
# push and waits for them (EXTERNALSECRET_TIMEOUT), then forces the two
# ExternalSecrets in openstack and waits for them to sync. A store or a
# PushSecret that stays unready exits 1 with what to read.
# ---------------------------------------------------------------------------
sync_ceph_client_keys() {
  local now ns name message
  local keys=(ceph-client-cinder ceph-client-cinder-backup)
  now="$(date +%s)"

  log "Forcing the Ceph key SecretStores to re-validate..."
  for ns in rook-ceph openstack; do
    kubectl annotate secretstore/openbao-ceph-store -n "${ns}" \
      "deploy.c5c3.io/reconcile-trigger=${now}" --overwrite || true
  done
  for ns in rook-ceph openstack; do
    if ! kubectl wait secretstore/openbao-ceph-store -n "${ns}" \
      --for=condition=Ready --timeout="${POD_TIMEOUT}s"; then
      log "ERROR: SecretStore ${ns}/openbao-ceph-store is not Ready; read 'kubectl -n ${ns} describe secretstore openbao-ceph-store' (a 403 means setup-auth.sh did not write the push-ceph-keys or read-ceph-keys role)."
      exit 1
    fi
  done

  log "Forcing the Ceph key PushSecrets to push..."
  for name in "${keys[@]}"; do
    kubectl annotate "pushsecret/${name}" -n rook-ceph "force-sync=${now}" --overwrite || true
  done
  for name in "${keys[@]}"; do
    if ! kubectl wait --for=condition=Ready "pushsecret/${name}" -n rook-ceph \
      --timeout="${EXTERNALSECRET_TIMEOUT}s"; then
      message="$(kubectl get "pushsecret/${name}" -n rook-ceph \
        -o "jsonpath={.status.conditions[?(@.type=='Ready')].message}" 2>/dev/null)" || message=""
      log "ERROR: PushSecret rook-ceph/${name} is not Ready: ${message:-<no Ready condition>}"
      exit 1
    fi
  done

  log "Forcing the Ceph key ExternalSecrets to sync..."
  for name in "${keys[@]}"; do
    kubectl annotate "externalsecret/${name}" -n openstack "force-sync=${now}" --overwrite || true
  done
  wait_for_externalsecrets openstack "${EXTERNALSECRET_TIMEOUT}" "${keys[@]}"
  log "Ceph client keys ${keys[*]} synced into openstack."
}

# ---------------------------------------------------------------------------
# wait_for_pods — Wait for pods matching a label selector to be Ready.
#
# Arguments:
#   $1 — namespace
#   $2 — label selector (e.g., app.kubernetes.io/name=openbao)
#   $3 — timeout in seconds
# ---------------------------------------------------------------------------
wait_for_pods() {
  local namespace="$1"
  local selector="$2"
  local timeout="$3"
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for pods with selector '${selector}' in namespace '${namespace}' to be Ready..."

  while true; do
    local total
    total=$(kubectl get pods -n "${namespace}" -l "${selector}" --no-headers 2>/dev/null | wc -l | tr -d ' ') || true

    if [[ "${total}" -gt 0 ]]; then
      local ready
      ready=$(kubectl get pods -n "${namespace}" -l "${selector}" -o json 2>/dev/null \
        | jq '[.items[] | select(.status.conditions[]? | select(.type == "Ready" and .status == "True"))] | length' 2>/dev/null) || true

      if [[ "${ready}" -eq "${total}" ]]; then
        log "All ${total} pod(s) with selector '${selector}' in '${namespace}' are Ready."
        return 0
      fi

      log "  ${ready:-0}/${total} pod(s) Ready for selector '${selector}' in '${namespace}'."
    else
      log "  No pods found yet for selector '${selector}' in '${namespace}'."
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for pods after ${timeout}s."
      kubectl get pods -n "${namespace}" -l "${selector}" 2>/dev/null || true
      exit 1
    fi

    sleep 10
  done
}

# ---------------------------------------------------------------------------
# wait_for_pods_running — Wait for pods to reach Running phase.
#
# Unlike wait_for_pods (which waits for Ready), this only requires pods to be
# in the Running phase. Useful for pods like OpenBao that only become Ready
# after an external init/unseal step.
#
# Arguments:
#   $1 — namespace
#   $2 — label selector (e.g., app.kubernetes.io/name=openbao)
#   $3 — timeout in seconds
# ---------------------------------------------------------------------------
wait_for_pods_running() {
  local namespace="$1"
  local selector="$2"
  local timeout="$3"
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for pods with selector '${selector}' in namespace '${namespace}' to be Running..."

  while true; do
    local total
    total=$(kubectl get pods -n "${namespace}" -l "${selector}" --no-headers 2>/dev/null | wc -l | tr -d ' ') || true

    if [[ "${total}" -gt 0 ]]; then
      local running
      running=$(kubectl get pods -n "${namespace}" -l "${selector}" -o json 2>/dev/null \
        | jq '[.items[] | select(.status.phase == "Running")] | length' 2>/dev/null) || true

      if [[ "${running}" -eq "${total}" ]]; then
        log "All ${total} pod(s) with selector '${selector}' in '${namespace}' are Running."
        return 0
      fi

      log "  ${running:-0}/${total} pod(s) Running for selector '${selector}' in '${namespace}'."
    else
      log "  No pods found yet for selector '${selector}' in '${namespace}'."
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for pods to reach Running phase after ${timeout}s."
      kubectl get pods -n "${namespace}" -l "${selector}" 2>/dev/null || true
      exit 1
    fi

    sleep 10
  done
}

# ---------------------------------------------------------------------------
# wait_for_externalsecrets — Wait for ExternalSecrets to reach SecretSynced.
#
# Arguments:
#   $1 — namespace
#   $2 — timeout in seconds
#   $3..N — ExternalSecret names
# ---------------------------------------------------------------------------
wait_for_externalsecrets() {
  local namespace="$1"
  local timeout="$2"
  shift 2
  local secrets=("$@")
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for ExternalSecrets to sync in namespace '${namespace}': ${secrets[*]}"

  while true; do
    local all_synced=true

    for secret in "${secrets[@]}"; do
      local synced_status
      synced_status=$(kubectl get externalsecret "${secret}" -n "${namespace}" -o json 2>/dev/null \
        | jq -r '.status.conditions[]? | select(.type == "Ready") | .status' 2>/dev/null) || true

      if [[ "${synced_status}" != "True" ]]; then
        local reason
        reason=$(kubectl get externalsecret "${secret}" -n "${namespace}" -o json 2>/dev/null \
          | jq -r '.status.conditions[]? | select(.type == "Ready") | .reason // "Unknown"' 2>/dev/null) || true
        log "  ExternalSecret '${secret}' not synced yet (reason: ${reason:-Pending})."
        all_synced=false
      fi
    done

    if [[ "${all_synced}" == "true" ]]; then
      log "All ExternalSecrets are synced."
      return 0
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for ExternalSecrets after ${timeout}s."
      kubectl get externalsecret -n "${namespace}" 2>/dev/null || true
      exit 1
    fi

    sleep 10
  done
}

# ---------------------------------------------------------------------------
# wait_for_crds — Wait until specific CRDs are registered in the API server.
#
# Arguments:
#   $1 — timeout in seconds
#   $2..N — CRD names (e.g., memcacheds.memcached.c5c3.io)
# ---------------------------------------------------------------------------
wait_for_crds() {
  local timeout="$1"
  shift
  local crds=("$@")
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for CRDs to be registered: ${crds[*]}"

  while true; do
    local all_found=true

    for crd in "${crds[@]}"; do
      if ! kubectl get crd "${crd}" &>/dev/null; then
        log "  CRD '${crd}' not registered yet."
        all_found=false
      fi
    done

    if [[ "${all_found}" == "true" ]]; then
      log "All required CRDs are registered."
      return 0
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "ERROR: Timed out waiting for CRDs after ${timeout}s."
      kubectl get crd 2>/dev/null | grep -E "$(IFS='|'; echo "${crds[*]}")" || true
      exit 1
    fi

    sleep 5
  done
}

# ---------------------------------------------------------------------------
# install_gateway_api_crds — Register the Gateway API CRDs before Flux owns them.
#
# Purpose: the Gateway API CRDs must be registered before the keystone-operator
# Pod starts, so its HTTPRoute watch finds the gateway.networking.k8s.io/v1 kind
# at startup. Without them the operator logs 'no matches for kind HTTPRoute' and
# never becomes Ready.
#
# Skip rationale: on a re-run against an already-provisioned cluster the CRDs
# already exist and may since be field-managed by another owner — the
# envoy-gateway chart via Flux's helm-controller. Re-asserting them with
# `kubectl apply --server-side` then fails with a field-manager conflict.
# Presence of all ten standard-channel CRDs AT the pinned bundle version
# already fulfills this step's purpose, so that case is skipped.
#
# A live bundle OLDER than the pin is reconciled: the run falls through to the
# server-side apply below and upgrades the CRDs in place, so a re-used dev
# cluster converges on GATEWAY_API_VERSION instead of needing a teardown. That
# direction is the one that matters, because a bundle older than the compiled-in
# gateway-api types silently prunes the fields the operators render.
#
# Convergence is deliberately ONE-WAY. A live bundle NEWER than the pin — routine
# when switching between branches that pin different versions — is warned about
# and skipped, never applied over. Applying an older schema in place would make
# the API server prune every field the older bundle does not know from the live
# Gateways and HTTPRoutes, which is the same silent-pruning failure this function
# exists to prevent, only inflicted deliberately. Upstream refuses part of that
# downgrade itself: the v1.5.0+ bundles ship a safe-upgrades
# ValidatingAdmissionPolicy that denies CRD writes annotated below v1.5.0.
#
# A live set carrying NO bundle-version annotation cannot be compared, so it also
# stays a warn-and-skip.
#
# Presence is probed per CRD, so an INCOMPLETE live set (some names present,
# some missing) is distinguishable from a bare cluster instead of silently
# taking the install path. It still attempts the install — a live bundle whose
# present CRDs are content-identical co-owns cleanly — but names the split set
# up front so the conflict, if it comes, is already diagnosed.
#
# --force-conflicts is deliberately NOT used: surfacing (or avoiding) the SSA
# conflict is correct; forcibly stealing field ownership from helm-controller is
# not. A conflict is therefore terminal and NOT retried — only transient
# failures (bundle fetch, API server hiccup) consume the retry budget.
# ---------------------------------------------------------------------------
install_gateway_api_crds() {
  # Standard-channel CRD names shipped by the GATEWAY_API_VERSION bundle. This
  # list is hand-maintained against that pin (see its definition above) — a
  # release that adds a standard-channel CRD needs its name added here, or the
  # presence check below passes on the stale set and, for a live bundle that
  # carries no comparable version annotation, skips the install.
  # NOTE: the bundle also ships a safe-upgrades ValidatingAdmissionPolicy and
  # its Binding — those are not CRDs and must stay out of this list.
  local gwapi_crds=(
    backendtlspolicies.gateway.networking.k8s.io
    gatewayclasses.gateway.networking.k8s.io
    gateways.gateway.networking.k8s.io
    grpcroutes.gateway.networking.k8s.io
    httproutes.gateway.networking.k8s.io
    listenersets.gateway.networking.k8s.io
    referencegrants.gateway.networking.k8s.io
    tcproutes.gateway.networking.k8s.io
    tlsroutes.gateway.networking.k8s.io
    udproutes.gateway.networking.k8s.io
  )

  # Probe each name separately. `kubectl get crd a b c` exits non-zero as soon
  # as ONE name is NotFound, which would make a partially-present set (a live
  # bundle whose standard channel differs from this pin by one CRD) look exactly
  # like a bare cluster and send the run down the install path — where the
  # co-owned CRDs then fail on a field-manager conflict.
  local gwapi_present=()
  local gwapi_missing=()
  local crd
  for crd in "${gwapi_crds[@]}"; do
    if kubectl get crd "${crd}" &>/dev/null; then
      gwapi_present+=("${crd}")
    else
      gwapi_missing+=("${crd}")
    fi
  done

  if (( ${#gwapi_missing[@]} == 0 )); then
    local live_bundle_version
    live_bundle_version="$(kubectl get crd httproutes.gateway.networking.k8s.io \
      -o jsonpath='{.metadata.annotations.gateway\.networking\.k8s\.io/bundle-version}' \
      2>/dev/null || true)"
    if [[ -z "${live_bundle_version}" ]]; then
      log "Gateway API CRDs already present (live bundle unknown); skipping install — another owner (e.g. the envoy-gateway chart via helm-controller) may manage them now."
      log "  WARNING: the live CRDs carry no bundle-version annotation, so the installed"
      log "           Gateway API version cannot be verified against the requested"
      log "           ${GATEWAY_API_VERSION} — an arbitrarily divergent bundle is accepted here."
      log "           Recreate the cluster (\`make teardown-infra\`) to install ${GATEWAY_API_VERSION}."
      return 0
    fi
    if [[ "${live_bundle_version}" == "${GATEWAY_API_VERSION}" ]]; then
      log "Gateway API CRDs already present (live bundle ${live_bundle_version}); skipping install — another owner (e.g. the envoy-gateway chart via helm-controller) may manage them now."
      return 0
    fi
    # Order the two versions so only the upgrade direction converges. `sort -V`
    # ranks the v-prefixed release tags the bundle annotation carries; the older
    # of the pair sorts first, so the live bundle is newer exactly when the pin
    # comes first.
    local gwapi_older
    gwapi_older="$(printf '%s\n%s\n' "${live_bundle_version}" "${GATEWAY_API_VERSION}" | sort -V | sed -n 1p)"
    if [[ "${gwapi_older}" == "${GATEWAY_API_VERSION}" ]]; then
      log "Gateway API CRDs already present (live bundle ${live_bundle_version}); skipping install — the live bundle is NEWER than the requested ${GATEWAY_API_VERSION}."
      log "  WARNING: this step never downgrades. Applying the older ${GATEWAY_API_VERSION} schema"
      log "           in place would make the API server prune every field it does not know"
      log "           from the live Gateways and HTTPRoutes, and the bundle's own safe-upgrades"
      log "           ValidatingAdmissionPolicy refuses part of that anyway."
      log "           Recreate the cluster (\`make teardown-infra\`) to install ${GATEWAY_API_VERSION}."
      return 0
    fi
    # Upgrade drift IS reconciled: fall through to the server-side apply so a
    # re-used cluster converges on the pin (see the docblock above).
    log "Gateway API CRDs present at bundle ${live_bundle_version}, older than the requested ${GATEWAY_API_VERSION};"
    log "  applying an in-place upgrade to ${GATEWAY_API_VERSION}. If another owner (e.g. the"
    log "  envoy-gateway chart via helm-controller) field-manages the bundle, the apply below"
    log "  fails on a field-manager conflict — see the ERROR path there."
  fi

  # server-side apply avoids the 'metadata.annotations: Too long' error that
  # client-side apply hits on the upstream CRD bundle.
  log "=== Installing Gateway API CRDs (${GATEWAY_API_VERSION}) ==="
  if (( ${#gwapi_present[@]} > 0 && ${#gwapi_missing[@]} > 0 )); then
    log "  WARNING: the cluster carries an INCOMPLETE Gateway API CRD set."
    log "           present: ${gwapi_present[*]}"
    log "           missing: ${gwapi_missing[*]}"
    log "           The present CRDs are likely field-managed by another owner (the"
    log "           envoy-gateway chart via helm-controller), so the bundle apply below"
    log "           may fail on a field-manager conflict — see the ERROR path there."
  fi
  local gwapi_attempts=3
  local gwapi_attempt=0
  local gwapi_delay=5
  local gwapi_output
  while (( gwapi_attempt < gwapi_attempts )); do
    gwapi_attempt=$((gwapi_attempt + 1))
    if gwapi_output="$(kubectl apply --server-side -f "${GATEWAY_API_CRDS_URL}" 2>&1)"; then
      printf '%s\n' "${gwapi_output}"
      break
    fi
    printf '%s\n' "${gwapi_output}"
    # A field-manager conflict is deterministic — another owner holds the
    # fields and --force-conflicts is deliberately not used (see the docblock),
    # so re-applying the identical bundle cannot succeed. Fail fast with the
    # real diagnosis instead of burning the backoff on a misleading
    # 'after N attempts' message. Everything else (bundle fetch, API server
    # hiccup) is transient and keeps its retries.
    if [[ "${gwapi_output}" == *"conflict"* ]]; then
      log "ERROR: Gateway API CRD apply hit a field-manager conflict — another owner"
      log "       (e.g. the envoy-gateway chart via helm-controller) already manages"
      log "       part of this bundle. Not retried: the conflict is deterministic."
      log "       Recreate the cluster (\`make teardown-infra && make deploy-infra\`) to"
      log "       install ${GATEWAY_API_VERSION} cleanly."
      exit 1
    fi
    # A downgrade the live bundle itself refuses. From v1.5.0 the standard bundle
    # ships a safe-upgrades ValidatingAdmissionPolicy that denies CRD writes
    # annotated below v1.5.0, and a live set whose status.storedVersions names a
    # version the requested bundle no longer serves is rejected the same way.
    # Neither message contains "conflict", so without this branch the deterministic
    # denial burns all three attempts and exits pointing at the download URL.
    # The version gate above catches this for a complete live set; an INCOMPLETE
    # one reaches the apply without a version comparison, which is how it still
    # happens.
    if [[ "${gwapi_output}" == *"prohibited by default"* || "${gwapi_output}" == *"storedVersions"* ]]; then
      log "ERROR: Gateway API CRD apply was REFUSED because it would downgrade the live"
      log "       bundle: the cluster carries a Gateway API newer than the requested"
      log "       ${GATEWAY_API_VERSION}, and neither its safe-upgrades admission policy nor"
      log "       its stored API versions allow going back. Not retried: the refusal is"
      log "       deterministic."
      log "       Recreate the cluster (\`make teardown-infra && make deploy-infra\`) to"
      log "       install ${GATEWAY_API_VERSION} cleanly."
      exit 1
    fi
    if (( gwapi_attempt >= gwapi_attempts )); then
      log "ERROR: Failed to install Gateway API CRDs after ${gwapi_attempts} attempts from ${GATEWAY_API_CRDS_URL}"
      exit 1
    fi
    log "  Gateway API CRD apply failed (attempt ${gwapi_attempt}/${gwapi_attempts}); retrying in ${gwapi_delay}s..."
    sleep "${gwapi_delay}"
  done
  log "Gateway API CRDs installed."
}

# ---------------------------------------------------------------------------
# install_envoy_gateway_crds — Register the gateway.envoyproxy.io CRDs.
#
# Purpose: the envoy-gateway HelmRelease runs with crds.enabled=false (see the
# CRD-ownership decision in deploy/bases/devstack/base/envoy-gateway.yaml), so nothing
# else registers the controller's own API group. The upstream release asset
# carries exactly the eight gateway.envoyproxy.io CRDs and none of the Gateway
# API group, so applying it cannot collide with the safe-upgrades
# ValidatingAdmissionPolicy the standard bundle installs.
#
# Skip rationale: these CRDs carry no version annotation comparable to the
# Gateway API bundle-version, so a complete live set cannot be reconciled
# against the pin and is skipped. On a cluster provisioned before the CRD
# ownership split the set is also field-managed by helm-controller (the chart
# installed it from its crds/ directory), where a re-assert would
# SSA-conflict. Bumping ENVOY_GATEWAY_VERSION therefore takes effect on a
# fresh cluster only (make teardown-infra).
# ---------------------------------------------------------------------------
install_envoy_gateway_crds() {
  # CRD names shipped by the ENVOY_GATEWAY_VERSION envoy-gateway-crds.yaml
  # asset. Hand-maintained against that pin, like the gwapi_crds list above: a
  # release that adds a CRD needs its name added here, or the presence check
  # below passes on the stale set and skips the install.
  local eg_crds=(
    backends.gateway.envoyproxy.io
    backendtrafficpolicies.gateway.envoyproxy.io
    clienttrafficpolicies.gateway.envoyproxy.io
    envoyextensionpolicies.gateway.envoyproxy.io
    envoypatchpolicies.gateway.envoyproxy.io
    envoyproxies.gateway.envoyproxy.io
    httproutefilters.gateway.envoyproxy.io
    securitypolicies.gateway.envoyproxy.io
  )

  # Probe each name separately for the same reason install_gateway_api_crds()
  # does: a partially-present set must stay distinguishable from a bare
  # cluster.
  local eg_present=()
  local eg_missing=()
  local crd
  for crd in "${eg_crds[@]}"; do
    if kubectl get crd "${crd}" &>/dev/null; then
      eg_present+=("${crd}")
    else
      eg_missing+=("${crd}")
    fi
  done

  if (( ${#eg_missing[@]} == 0 )); then
    log "Envoy Gateway CRDs already present; skipping install — they carry no"
    log "  comparable version annotation, so convergence on ${ENVOY_GATEWAY_VERSION} cannot"
    log "  be verified. Recreate the cluster (\`make teardown-infra\`) to re-install."
    return 0
  fi

  log "=== Installing Envoy Gateway CRDs (${ENVOY_GATEWAY_VERSION}) ==="
  if (( ${#eg_present[@]} > 0 && ${#eg_missing[@]} > 0 )); then
    log "  WARNING: the cluster carries an INCOMPLETE Envoy Gateway CRD set."
    log "           present: ${eg_present[*]}"
    log "           missing: ${eg_missing[*]}"
    log "           The present CRDs may be field-managed by another owner (a"
    log "           pre-split envoy-gateway chart install via helm-controller), so"
    log "           the apply below may fail on a field-manager conflict."
  fi
  local eg_attempts=3
  local eg_attempt=0
  local eg_delay=5
  local eg_output
  while (( eg_attempt < eg_attempts )); do
    eg_attempt=$((eg_attempt + 1))
    if eg_output="$(kubectl apply --server-side -f "${ENVOY_GATEWAY_CRDS_URL}" 2>&1)"; then
      printf '%s\n' "${eg_output}"
      break
    fi
    printf '%s\n' "${eg_output}"
    # Mirrors the gwapi apply above: a field-manager conflict is deterministic,
    # so fail fast instead of burning the retry budget on it.
    if [[ "${eg_output}" == *"conflict"* ]]; then
      log "ERROR: Envoy Gateway CRD apply hit a field-manager conflict — another owner"
      log "       (a pre-split envoy-gateway chart install via helm-controller) already"
      log "       manages part of this set. Not retried: the conflict is deterministic."
      log "       Recreate the cluster (\`make teardown-infra && make deploy-infra\`) to"
      log "       install ${ENVOY_GATEWAY_VERSION} cleanly."
      exit 1
    fi
    if (( eg_attempt >= eg_attempts )); then
      log "ERROR: Failed to install Envoy Gateway CRDs after ${eg_attempts} attempts from ${ENVOY_GATEWAY_CRDS_URL}"
      exit 1
    fi
    log "  Envoy Gateway CRD apply failed (attempt ${eg_attempt}/${eg_attempts}); retrying in ${eg_delay}s..."
    sleep "${eg_delay}"
  done
  log "Envoy Gateway CRDs installed."
}

# ---------------------------------------------------------------------------
# preflight_checks — Verify prerequisites before deployment.
# ---------------------------------------------------------------------------
preflight_checks() {
  log "Running pre-flight checks..."

  # INFRA_ONLY=true scales every CobaltCore OpenStack operator to zero, so
  # nothing would admit or reconcile the bundled ControlPlane CR: its admission
  # probe could only time out, after the whole stack is applied. INFRA_ONLY is
  # read by indirect expansion for the reason preflight_external_cluster gives.
  local infra_only=INFRA_ONLY
  if [[ "${!infra_only}" == "true" && "${WITH_CONTROLPLANE}" == "true" && "${WITH_CONTROLPLANE_CR}" == "true" ]]; then
    log "ERROR: INFRA_ONLY=true does not support WITH_CONTROLPLANE_CR=true: this cluster runs no CobaltCore OpenStack operator to admit or reconcile the ControlPlane CR."
    exit 1
  fi

  # Check that required CLI tools are available.
  # Flux CLI is intentionally omitted: bootstrap now installs flux-operator and
  # applies a FluxInstance via kubectl, and source reconciles use kubectl
  # annotate. The external-cluster mode creates no kind cluster and loads no
  # image into one, so it needs neither docker nor kind.
  local required=(docker kind kubectl jq)
  if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
    required=(kubectl jq)
  fi
  local cmd
  for cmd in "${required[@]}"; do
    if ! command -v "${cmd}" &>/dev/null; then
      log "ERROR: '${cmd}' is not installed or not in PATH."
      exit 1
    fi
  done

  # yq is a hard dependency only on the WITH_CONTROLPLANE path: Step 5 pipes the
  # rendered infrastructure overlay through `yq eval` to drop the MariaDB/Memcached
  # CRs (the ControlPlane provisions those in managed mode). Check it up front so
  # the run fails here instead of deep in Step 5 after a kind cluster already
  # exists. The default Quick Start stays yq-free.
  if [[ "${WITH_CONTROLPLANE}" == "true" ]]; then
    if ! command -v yq &>/dev/null; then
      log "ERROR: WITH_CONTROLPLANE=true requires 'yq' on PATH (used to drop MariaDB/Memcached from the infrastructure overlay)."
      exit 1
    fi
    require_mikefarah_yq
  fi

  if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
    preflight_external_cluster
  else
    # The kind Gateway is a NodePort behind the kind host port, which has no
    # source ranges to set.
    if [[ -n "${PUBLIC_SOURCE_RANGES}" ]]; then
      log "ERROR: PUBLIC_SOURCE_RANGES is read only under EXTERNAL_CLUSTER=true EXTERNAL_LOADBALANCER=true; the kind Gateway is reached through the kind host port."
      exit 1
    fi
    # The lab Ceph needs raw block volumes and three OSDs per node; neither kind nor
    # CI runs it yet.
    if [[ "${WITH_CEPH}" == "true" ]]; then
      log "ERROR: WITH_CEPH=true is not supported in kind mode: the Ceph overlay exists only under deploy/overlays/metal-stack, and Ceph on kind and in CI is tracked by #1339."
      exit 1
    fi
    # Check that Docker is running.
    if ! docker info &>/dev/null; then
      log "ERROR: Docker is not running. Please start Docker and try again."
      exit 1
    fi
  fi

  log "Pre-flight checks passed."
}

# ---------------------------------------------------------------------------
# preflight_public_source_ranges — Check the Gateway's knobs before anything
# is applied: require mikefarah/yq where render_envoy_proxy needs it, refuse
# PUBLIC_SOURCE_RANGES beside EXTERNAL_LOADBALANCER other than true, where the
# proxy Service is a ClusterIP Service that takes no source ranges, and refuse
# an entry that is no IPv4 CIDR. Commas and blanks both separate entries. The
# shoot's networks are added in Step 1 (resolve_public_source_ranges).
# ---------------------------------------------------------------------------
preflight_public_source_ranges() {
  # render_envoy_proxy writes the ClusterIP type or the ranges with yq; the
  # default, a LoadBalancer for every source, passes the render unchanged.
  if [[ "${EXTERNAL_LOADBALANCER}" != "true" || -n "${PUBLIC_SOURCE_RANGES}" ]]; then
    if ! command -v yq &>/dev/null; then
      log "ERROR: EXTERNAL_LOADBALANCER other than true and PUBLIC_SOURCE_RANGES need 'yq' on PATH (Step 5 writes the Gateway's Service with it)."
      exit 1
    fi
    require_mikefarah_yq
  fi
  [[ -n "${PUBLIC_SOURCE_RANGES}" ]] || return 0
  if [[ "${EXTERNAL_LOADBALANCER}" != "true" ]]; then
    log "ERROR: PUBLIC_SOURCE_RANGES needs EXTERNAL_LOADBALANCER=true: under EXTERNAL_LOADBALANCER='${EXTERNAL_LOADBALANCER}' the Gateway's Service is a ClusterIP Service, which no source reaches from outside the cluster."
    exit 1
  fi
  local range
  while IFS= read -r range; do
    if ! valid_ipv4_cidr "${range}"; then
      log "ERROR: PUBLIC_SOURCE_RANGES holds '${range}', which is no IPv4 CIDR (a.b.c.d/n)."
      exit 1
    fi
  done < <(split_ranges "${PUBLIC_SOURCE_RANGES}")
}

# split_ranges LIST — LIST, split at commas and blanks, one entry per line,
# without empty entries. read splits without pathname expansion, so an entry
# is never globbed; the length guard keeps bash 3.2 from failing on an empty
# array under set -u.
split_ranges() {
  local list="${1//,/ }" entry
  local -a entries=()
  read -r -a entries <<<"${list//$'\t'/ }"
  [[ ${#entries[@]} -gt 0 ]] || return 0
  for entry in "${entries[@]}"; do
    printf '%s\n' "${entry}"
  done
}

# valid_ipv4_cidr CIDR — Return 0 when CIDR is a.b.c.d/n with every octet at
# most 255 and n at most 32.
valid_ipv4_cidr() {
  [[ "$1" =~ ^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})/([0-9]|[12][0-9]|3[0-2])$ ]] || return 1
  local i
  for i in 1 2 3 4; do
    (( 10#${BASH_REMATCH[i]} <= 255 )) || return 1
  done
}

# ---------------------------------------------------------------------------
# preflight_external_cluster — The EXTERNAL_CLUSTER=true half of preflight_checks.
#
# Refuses every kind-bound opt-in that is set, then an EXTERNAL_OVERLAY without
# the two kustomizations Steps 3 and 5 apply, then WITH_NFS=true for an overlay
# without the nfs/ kustomization Step 3 applies in place of deploy/overlays/kind/nfs,
# then WITH_CHAOS_MESH=true for one without the chaos-mesh/ kustomization Step 3
# applies in place of deploy/overlays/kind/chaos-mesh, then WITH_DIZZY=true for one
# without the dizzy/ kustomization Step 3 applies in place of deploy/overlays/kind/dizzy,
# then WITH_PROMETHEUS=true for one without the prometheus/ kustomization Step 3
# applies in place of deploy/overlays/kind/prometheus, then WITH_CEPH=true for one
# without the ceph/ and ceph/cluster/ kustomizations Steps 3 and 5 apply, then
# an overlay whose by-hand
# controlplane/ does not render exactly one ControlPlane,
# openstack/CONTROLPLANE_NAME, or, without WITH_NFS=true, one with a Cinder
# backend on the in-cluster NFS server, or, without WITH_CEPH=true, one with a
# Cinder RBD entry on a monitor of the lab Ceph, then a kubeconfig context
# whose API server does not answer, cheapest first and each before anything
# is applied.
# The refusals are checked in the order below so the message names the flag the
# caller set: WITH_VPA=true has already folded into WITH_METRICS_SERVER=true at
# the top of the script. The flags are read by indirect expansion (${!flag})
# rather than as literal `"${WITH_X}" == "true"` tests, because each
# tests/unit/hack/deploy_infra_<flag>_flag.bats counts those literals and a
# second gate here would change the count. The overlay checks of WITH_NFS,
# WITH_CHAOS_MESH, WITH_DIZZY, WITH_PROMETHEUS and WITH_CEPH below are literal
# gates, and those five tests count them.
#
# Logs the context and the API server URL, so the transcript records which
# cluster the run went to.
# ---------------------------------------------------------------------------
preflight_external_cluster() {
  local entry flag
  for entry in \
    "WITH_VPA|the platform runs Gardener's VPA, so nothing is installed; opt a workload in with its verticalAutoscaling block (spec.sizing.<component>.<workload>.verticalAutoscaling on the ControlPlane)" \
    "WITH_METRICS_SERVER|the platform serves v1beta1.metrics.k8s.io, so nothing is installed; scale an API with its autoscaling block (spec.sizing.<component>.api.autoscaling on the ControlPlane)" \
    "WITH_REGISTRY_CACHE|the pull-through cache needs the kind Docker network" \
    "WITH_OVN_KERNEL_MODULES|it loads kernel modules on the host" \
    "WITH_FRR_K8S|its DaemonSet starts a second zebra in the host network namespace of every labelled node, and a metal-stack machine runs its own FRR there; the host FRR carries the fabric VRF instead"; do
    flag="${entry%%|*}"
    if [[ "${!flag}" == "true" ]]; then
      log "ERROR: EXTERNAL_CLUSTER=true does not support ${flag}=true: ${entry#*|}"
      exit 1
    fi
  done

  if [[ ! -f "${OVERLAY_ROOT}/base/kustomization.yaml" ||
    ! -f "${OVERLAY_ROOT}/infrastructure/kustomization.yaml" ]]; then
    log "ERROR: EXTERNAL_OVERLAY='${EXTERNAL_OVERLAY}' has no base/ and infrastructure/ kustomization (resolved to ${OVERLAY_ROOT})."
    exit 1
  fi

  # Step 5 issues the Gateway's certificate from this template once it knows
  # the Gateway's suffix (configure_public_gateway).
  if [[ ! -f "${OVERLAY_ROOT}/infrastructure/gateway-certificate.yaml" ]]; then
    log "ERROR: EXTERNAL_OVERLAY='${EXTERNAL_OVERLAY}' has no infrastructure/gateway-certificate.yaml, the template of the Gateway's certificate Step 5 applies (resolved to ${OVERLAY_ROOT})."
    exit 1
  fi
  preflight_public_source_ranges

  # The clients of the kind NFS overlay need nfs and nfsv4, which this mode does
  # not load on the host, so WITH_NFS=true takes the overlay's own nfs/. The
  # file is tested, so an nfs/ directory without a kustomization is refused as
  # well.
  if [[ "${WITH_NFS}" == "true" && ! -f "${OVERLAY_ROOT}/nfs/kustomization.yaml" ]]; then
    log "ERROR: EXTERNAL_CLUSTER=true WITH_NFS=true needs ${OVERLAY_ROOT}/nfs/kustomization.yaml, which does not exist (EXTERNAL_OVERLAY='${EXTERNAL_OVERLAY}'). deploy/overlays/kind/nfs is not applied to an external cluster: its clients need the nfs and nfsv4 modules on every node, which this mode does not load."
    exit 1
  fi

  # The lab Ceph is two kustomizations: the operator in Step 3 and, once its
  # CRDs are registered, the cluster in Step 5. Both files are tested.
  if [[ "${WITH_CEPH}" == "true" && ( ! -f "${OVERLAY_ROOT}/ceph/kustomization.yaml" ||
    ! -f "${OVERLAY_ROOT}/ceph/cluster/kustomization.yaml" ) ]]; then
    log "ERROR: EXTERNAL_CLUSTER=true WITH_CEPH=true needs ${OVERLAY_ROOT}/ceph/kustomization.yaml and ${OVERLAY_ROOT}/ceph/cluster/kustomization.yaml, which do not both exist (EXTERNAL_OVERLAY='${EXTERNAL_OVERLAY}')."
    exit 1
  fi

  # The kind Chaos Mesh overlay selects pods in every namespace and needs the
  # NetworkChaos modules this mode does not load on the host, so
  # WITH_CHAOS_MESH=true takes the overlay's own chaos-mesh/, tested by file.
  if [[ "${WITH_CHAOS_MESH}" == "true" && ! -f "${OVERLAY_ROOT}/chaos-mesh/kustomization.yaml" ]]; then
    log "ERROR: EXTERNAL_CLUSTER=true WITH_CHAOS_MESH=true needs ${OVERLAY_ROOT}/chaos-mesh/kustomization.yaml, which does not exist (EXTERNAL_OVERLAY='${EXTERNAL_OVERLAY}'). deploy/overlays/kind/chaos-mesh is not applied to an external cluster: it lets an experiment select a pod in every namespace and relies on kernel modules that this mode does not load on the host."
    exit 1
  fi

  # The kind dizzy overlay publishes VictoriaMetrics on a NodePort that only a
  # kind node maps to a host port and keeps the metrics in an emptyDir, so
  # WITH_DIZZY=true takes the overlay's own dizzy/, tested by file.
  if [[ "${WITH_DIZZY}" == "true" && ! -f "${OVERLAY_ROOT}/dizzy/kustomization.yaml" ]]; then
    log "ERROR: EXTERNAL_CLUSTER=true WITH_DIZZY=true needs ${OVERLAY_ROOT}/dizzy/kustomization.yaml, which does not exist (EXTERNAL_OVERLAY='${EXTERNAL_OVERLAY}'). deploy/overlays/kind/dizzy is not applied to an external cluster: it publishes VictoriaMetrics on NodePort 30428, which only a kind node maps to a host port, and keeps the metrics in an emptyDir."
    exit 1
  fi

  # The kind Prometheus overlay applies the Namespace monitoring without what
  # the overlay's base/ sets on it and keeps the metrics in an emptyDir, so
  # WITH_PROMETHEUS=true takes the overlay's own prometheus/, tested by file.
  if [[ "${WITH_PROMETHEUS}" == "true" && ! -f "${OVERLAY_ROOT}/prometheus/kustomization.yaml" ]]; then
    log "ERROR: EXTERNAL_CLUSTER=true WITH_PROMETHEUS=true needs ${OVERLAY_ROOT}/prometheus/kustomization.yaml, which does not exist (EXTERNAL_OVERLAY='${EXTERNAL_OVERLAY}'). deploy/overlays/kind/prometheus is not applied to an external cluster: it applies the Namespace monitoring without the label and the annotation the overlay's base set, and keeps the metrics in an emptyDir."
    exit 1
  fi

  # The reader applies the overlay's controlplane/ by hand after this run, while
  # Step 7 seeds the admin-password paths of openstack/${CONTROLPLANE_NAME} alone:
  # a ControlPlane under another namespace or name, a second one, or one without a
  # namespace (applied to the context's namespace) would read paths nothing
  # seeded. The identity is read from the render, which contacts no cluster. The
  # bundled CR of WITH_CONTROLPLANE_CR=true is renamed to match instead.
  if [[ "${WITH_CONTROLPLANE}" == "true" && "${WITH_CONTROLPLANE_CR}" != "true" &&
    -f "${OVERLAY_ROOT}/controlplane/kustomization.yaml" ]]; then
    local overlay_cp
    if ! overlay_cp="$(kubectl kustomize "${OVERLAY_ROOT}/controlplane" |
      yq -N -r 'select(.kind == "ControlPlane") | (.metadata.namespace // "") + "/" + .metadata.name')"; then
      log "ERROR: cannot render ${OVERLAY_ROOT}/controlplane (the error is above)."
      exit 1
    fi
    if [[ -z "${overlay_cp}" || "${overlay_cp}" == *$'\n'* ]]; then
      overlay_cp="${overlay_cp//$'\n'/, }"
      log "ERROR: ${OVERLAY_ROOT}/controlplane must render exactly one ControlPlane (got: ${overlay_cp:-none}); Step 7 seeds only openstack/${CONTROLPLANE_NAME}."
      exit 1
    fi
    if [[ "${overlay_cp}" != "openstack/${CONTROLPLANE_NAME}" ]]; then
      log "ERROR: ${OVERLAY_ROOT}/controlplane renders ControlPlane '${overlay_cp}', but Step 7 seeds openstack/${CONTROLPLANE_NAME}; keep the CR in the openstack namespace and set CONTROLPLANE_NAME to its name."
      exit 1
    fi
    # A Cinder backend on the in-cluster NFS server, the Service nfs-server in
    # openstack, mounts a server only WITH_NFS=true deploys. Without it the
    # backend's pod never starts and the ControlPlane never becomes Ready, which
    # the reader would see only in the wait after the apply. The names are the
    # ones that resolve from csi-nfs-node in kube-system, which mounts the share,
    # in any case and the full name with the root's trailing dot as well; a
    # backend on any other server, a filer, needs no WITH_NFS=true, and Step 1
    # checks that the cluster can mount it (check_external_cluster).
    if [[ "${WITH_NFS}" != "true" ]]; then
      local nfs_backends
      if ! nfs_backends="$(kubectl kustomize "${OVERLAY_ROOT}/controlplane" |
        yq -N -r 'select(.kind == "ControlPlane") | .spec.services.cinder | (.backends // []) + [.backupBackend] | map(select(.nfs.server // "" | test("(?i)^nfs-server[.]openstack([.]svc([.]cluster[.]local[.]?)?)?$")) | .name) | join(" ")')"; then
        log "ERROR: cannot render ${OVERLAY_ROOT}/controlplane (the error is above)."
        exit 1
      fi
      if [[ -n "${nfs_backends}" ]]; then
        log "ERROR: ${OVERLAY_ROOT}/controlplane puts the Cinder backends ${nfs_backends} on the in-cluster NFS server nfs-server.openstack, which only WITH_NFS=true deploys; rerun with WITH_NFS=true."
        exit 1
      fi
    fi
    # The same holds for an RBD entry, volume backend or backup target, on a
    # monitor of the lab Ceph: Rook names each monitor's Service
    # rook-ceph-mon-<letter> in the CephCluster's namespace, rook-ceph, and
    # only WITH_CEPH=true deploys that Ceph and hands the users' keys to
    # openstack. Without it the entry waits for its key Secret and the
    # ControlPlane never becomes Ready. The names are the monitor's in every
    # form that resolves, in any case and with the root's trailing dot; an
    # entry on another Ceph, reached by another name or by address, needs no
    # WITH_CEPH=true.
    if [[ "${WITH_CEPH}" != "true" ]]; then
      local ceph_backends
      if ! ceph_backends="$(kubectl kustomize "${OVERLAY_ROOT}/controlplane" |
        yq -N -r 'select(.kind == "ControlPlane") | .spec.services.cinder | (.backends // []) + [.backupBackend] | map(select((.rbd.monitors // []) | any_c(test("(?i)^rook-ceph-mon-[a-z]+[.]rook-ceph([.]svc([.]cluster[.]local[.]?)?)?$"))) | .name) | join(" ")')"; then
        log "ERROR: cannot render ${OVERLAY_ROOT}/controlplane (the error is above)."
        exit 1
      fi
      if [[ -n "${ceph_backends}" ]]; then
        log "ERROR: ${OVERLAY_ROOT}/controlplane puts the Cinder backends ${ceph_backends} on the lab Ceph in rook-ceph, which only WITH_CEPH=true deploys; rerun with WITH_CEPH=true."
        exit 1
      fi
    fi
  fi

  # Every later step is a kubectl apply against this context, so an unreachable
  # API server ends the run here, with kubectl's own error.
  local out
  if ! out="$(kubectl version --request-timeout=10s 2>&1)"; then
    log "ERROR: the API server of the current kubeconfig context does not answer:"
    log "         ${out}"
    exit 1
  fi
  log "Kubeconfig context  : $(kubectl config current-context 2>/dev/null || echo '<none>')"
  log "API server          : $(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}' 2>/dev/null || true)"
}

# ---------------------------------------------------------------------------
# relocated_object_exists — Probe one retired object for
# check_relocated_infrastructure, treating only a definite miss as absence.
#
# Returns 0 when the object exists and 1 when the API server reports it — or,
# for a CRD that was never installed, its whole resource type — as missing. Any
# OTHER kubectl failure exits the script: a connection refused, an expired
# credential, an RBAC denial on `get namespaces`, or a discovery error is not
# evidence that the retired stack is gone, and silently reading it as such turns
# the guard into a no-op exactly when it is needed. That is not hypothetical
# here: the guard runs immediately after cap_node_nofile restarts containerd on
# every kind node — taking the static kube-apiserver pod with it — and the
# follow-up wait_for_node_ready is best-effort, logging a warning and returning 0
# on timeout. Both lookups would then fail with connection refused and wave a
# pre-relocation cluster straight through to Step 2.
#
# Arguments: the `kubectl get` arguments naming the object.
# ---------------------------------------------------------------------------
relocated_object_exists() {
  local out rc
  out="$(kubectl get "$@" 2>&1)"
  rc=$?

  if [[ ${rc} -eq 0 ]]; then
    return 0
  fi

  # The three shapes in which the API server gives a DEFINITE negative answer:
  # "not found" for an absent object, and — for the GarageCluster lookup on a
  # cluster whose CRDs Step 5 has not installed yet, the clean-cluster case —
  # either the client-side discovery miss ("doesn't have a resource type") or
  # its server-side counterpart ("could not find the requested resource").
  if grep -qiE "not found|doesn't have a resource type|could not find the requested resource" \
    <<<"${out}"; then
    return 1
  fi

  log "ERROR: cannot determine whether this cluster predates the shared-services"
  log "       relocation — 'kubectl get $*' failed:"
  log "         ${out}"
  log "       Refusing to continue: an unreadable cluster is not an empty one, and"
  log "       deploying on top of a pre-relocation stack leaves a second unsealed"
  log "       OpenBao serving every historical secret. Restore access and rerun."
  exit 1
}

# ---------------------------------------------------------------------------
# check_relocated_infrastructure — Refuse to run against a pre-relocation stack.
#
# The shared OpenBao cluster moved out of openbao-system, and the Garage object
# store out of openstack, into shared-services. Both keep their state in
# namespace-scoped StatefulSet PVCs, so the move does not carry the data over:
# this script brings up EMPTY volumes in shared-services and nothing prunes what
# stays behind. `kubectl apply -k` (Step 3/5) does not prune, and
# deploy/bases/flux/fluxinstance.yaml declares no spec.sync, so Flux never
# reconciles-and-prunes the repo either.
#
# Left in place, the retired OpenBao namespace keeps a second, unsealed instance
# serving every historical secret on openbao.openbao-system.svc:8200, plus the
# plaintext root token and all unseal keys in Secret openbao-init-keys and the
# server key in openbao-tls — unowned, unrotated, and no longer watched by
# anyone, while ESO is repointed at the new empty instance. The retired
# GarageCluster likewise keeps serving the objects Glance's database still points
# at while Glance is repointed at empty buckets, so every image stays `active`
# and every download 404s. Neither degrades visibly, so fail loudly here and let
# the operator delete them explicitly.
#
# Runs after Step 1 (the cluster exists) and before Step 2 applies any manifest.
# On a fresh cluster every lookup below reports the object missing and the
# function is a no-op. ALLOW_PRE_RELOCATION=true downgrades the abort to a
# warning for a migration window in which both stacks run side by side.
# ---------------------------------------------------------------------------
check_relocated_infrastructure() {
  local stale=false

  if relocated_object_exists namespace openbao-system; then
    stale=true
    log "ERROR: namespace 'openbao-system' still exists. The shared OpenBao cluster"
    log "       moved to 'shared-services' and this is a clean-install change: the"
    log "       raft store does NOT move with it, and nothing prunes the old one."
    log "       The old namespace still holds a running, unsealed OpenBao plus the"
    log "       plaintext root token and unseal keys in Secret openbao-init-keys."
    log "       Delete it explicitly before rerunning:"
    log "         kubectl delete namespace openbao-system"
  fi

  if relocated_object_exists garagecluster garage -n openstack; then
    stale=true
    log "ERROR: GarageCluster 'garage' still exists in 'openstack'. The Garage object"
    log "       store moved to 'shared-services' and its buckets are re-created empty"
    log "       there. The old cluster keeps running on the objects Glance's database"
    log "       still references, so leaving it costs node storage and makes every"
    log "       pre-existing image report active while its download 404s."
    log "       Delete it explicitly before rerunning, then remove the PVCs its"
    log "       StatefulSet leaves behind — and ONLY those: this namespace also"
    log "       holds the MariaDB volume carrying the Keystone database."
    log "         kubectl delete garagecluster garage -n openstack"
    log "         kubectl get pvc -n openstack | grep garage   # delete only these"
  fi

  if [[ "${stale}" == "true" ]]; then
    if [[ "${ALLOW_PRE_RELOCATION}" == "true" ]]; then
      log "WARNING: ALLOW_PRE_RELOCATION=true — continuing against a pre-relocation"
      log "         cluster. Both stacks now run side by side, which is the"
      log "         split-brain described above; delete the retired one once its"
      log "         secrets have been read out."
      return 0
    fi
    log "Aborting: this cluster predates the shared-services relocation."
    log "          Read the retired instance's secrets out BEFORE deleting it —"
    log "          openbao-init-keys has no second copy. Set"
    log "          ALLOW_PRE_RELOCATION=true to run both stacks side by side for a"
    log "          migration window instead of deleting first."
    exit 1
  fi
}

# ---------------------------------------------------------------------------
# check_external_cluster — Refuse an external cluster the stack cannot come up on.
#
# Runs in Step 1 under EXTERNAL_CLUSTER=true, in place of the kind cluster
# creation. It needs a reachable cluster, which is why it is not part of
# preflight_checks. Each check aborts on a definite negative and, in the posture
# of relocated_object_exists, on any other kubectl failure too: an unreadable
# cluster is not one that passed.
#
#   1. A default StorageClass. The lab overlay's OpenBao, MariaDB and Garage
#      volumes, its NFS export claim under WITH_NFS=true, its Prometheus claim
#      under WITH_PROMETHEUS=true, the proving OpenBaoCluster (storage.size
#      1Gi) and every volume the ControlPlane provisions name no class and
#      bind to it; without one the claims stay Pending and the first wait on
#      them times out.
#   2. No DaemonSet node-local-dns in kube-system. The openbao-operator's
#      NetworkPolicy allows DNS to the pods of spec.network.dnsNamespace; a
#      host-networked resolver needs spec.network.dnsEndpointIPs, which nothing
#      in this repository sets.
#   3. At least one Ready node.
#   4. Under WITH_NFS=true, no CSIDriver nfs.csi.k8s.io that the HelmRelease
#      kube-system/csi-driver-nfs did not install, read from the two labels
#      the helm-controller sets on every object of a release. Step 3 would
#      delete a platform driver's CSIDriver that lacks the Ephemeral mode, and
#      the HelmRelease would adopt the platform's Helm release of the same
#      name, which the teardown then uninstalls.
#   5. Under WITH_NFS=true, when the overlay ships nfs/client-policy.yaml: a
#      node network that holds every node (resolve_nfs_node_network).
#   6. Otherwise, when preflight read the overlay's by-hand controlplane/ and
#      its ControlPlane puts a Cinder backend on NFS, a filer since preflight
#      refused the in-cluster server: a CSIDriver nfs.csi.k8s.io that lists the
#      Ephemeral lifecycle mode. The cinder pods mount every export as an
#      inline volume of that driver, which the kubelet mounts only for that
#      mode, and without WITH_NFS=true nothing installs it; the pods would hang
#      in ContainerCreating and the ControlPlane would never become Ready.
#   7. Under PUBLIC_SOURCE_RANGES: the pod and node networks the Gateway
#      admits beside the ranges (resolve_public_source_ranges).
#
# The class, the node names, the node network, the NFS driver's modes and the
# Gateway's sources are logged, so the transcript records what the cluster
# had.
# ---------------------------------------------------------------------------
check_external_cluster() {
  local out rc

  # JSON reads keep stderr out of the capture: a kubectl warning would corrupt
  # the document, and on a failure the error lands right above the abort.
  rc=0
  out="$(kubectl get storageclass -o json)" || rc=$?
  if [[ ${rc} -ne 0 ]]; then
    log "ERROR: cannot list the cluster's StorageClasses (kubectl's error is above)."
    exit 1
  fi
  local default_class
  default_class="$(jq -r '[.items[] | select(.metadata.annotations["storageclass.kubernetes.io/is-default-class"] == "true") | .metadata.name] | first // empty' <<<"${out}")"
  if [[ -z "${default_class}" ]]; then
    log "ERROR: the cluster has no default StorageClass. The lab overlay, the proving"
    log "       OpenBaoCluster and the ControlPlane name no class, so every volume of"
    log "       the stack binds to the default one; without it the claims stay Pending"
    log "       and the first wait on them times out. Annotate one class with"
    log "       storageclass.kubernetes.io/is-default-class=true and rerun."
    exit 1
  fi
  log "Default StorageClass: ${default_class}"

  rc=0
  out="$(kubectl get daemonset node-local-dns -n kube-system 2>&1)" || rc=$?
  if [[ ${rc} -eq 0 ]]; then
    log "ERROR: DaemonSet kube-system/node-local-dns exists. The openbao-operator's"
    log "       NetworkPolicy allows DNS only to the pods of spec.network.dnsNamespace;"
    log "       a host-networked resolver needs spec.network.dnsEndpointIPs, which"
    log "       nothing in this repository sets. The OpenBao instances would lose DNS."
    exit 1
  fi
  if ! grep -qiE "not found|doesn't have a resource type|could not find the requested resource" \
    <<<"${out}"; then
    log "ERROR: cannot determine whether DaemonSet kube-system/node-local-dns exists:"
    log "         ${out}"
    exit 1
  fi

  rc=0
  out="$(kubectl get nodes -o json)" || rc=$?
  if [[ ${rc} -ne 0 ]]; then
    log "ERROR: cannot list the cluster's nodes (kubectl's error is above)."
    exit 1
  fi
  local nodes_json="${out}"
  local ready_nodes
  ready_nodes="$(jq -r '[.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .metadata.name] | join(" ")' <<<"${out}")"
  if [[ -z "${ready_nodes}" ]]; then
    log "ERROR: the cluster has no Ready node."
    exit 1
  fi
  log "Ready nodes         : ${ready_nodes}"

  if [[ "${WITH_NFS}" == "true" ]]; then
    # An absent CSIDriver prints nothing under --ignore-not-found, and stderr
    # stays out of the capture, so a kubectl warning cannot pass for a label.
    rc=0
    out="$(kubectl get csidriver nfs.csi.k8s.io --ignore-not-found \
      -o 'jsonpath={.metadata.labels.helm\.toolkit\.fluxcd\.io/namespace}/{.metadata.labels.helm\.toolkit\.fluxcd\.io/name}')" || rc=$?
    if [[ ${rc} -ne 0 ]]; then
      log "ERROR: cannot determine whether CSIDriver/nfs.csi.k8s.io exists (kubectl's error is above)."
      exit 1
    fi
    if [[ -n "${out}" && "${out}" != "kube-system/csi-driver-nfs" ]]; then
      log "ERROR: CSIDriver/nfs.csi.k8s.io exists and was not installed by the HelmRelease"
      log "       kube-system/csi-driver-nfs (helm.toolkit.fluxcd.io namespace/name labels: '${out}')."
      log "       The cluster runs its own NFS CSI driver; WITH_NFS=true would replace or"
      log "       adopt it. Deploy without WITH_NFS=true."
      exit 1
    fi

    if [[ -f "${OVERLAY_ROOT}/nfs/client-policy.yaml" ]]; then
      resolve_nfs_node_network "${nodes_json}"
    fi
  elif [[ "${WITH_CONTROLPLANE}" == "true" && "${WITH_CONTROLPLANE_CR}" != "true" &&
    -f "${OVERLAY_ROOT}/controlplane/kustomization.yaml" ]]; then
    local nfs_backends
    if ! nfs_backends="$(kubectl kustomize "${OVERLAY_ROOT}/controlplane" |
      yq -N -r 'select(.kind == "ControlPlane") | .spec.services.cinder | (.backends // []) + [.backupBackend] | map(select(.nfs != null) | .name) | join(" ")')"; then
      log "ERROR: cannot render ${OVERLAY_ROOT}/controlplane (the error is above)."
      exit 1
    fi
    if [[ -n "${nfs_backends}" ]]; then
      # An absent CSIDriver prints nothing under --ignore-not-found, and stderr
      # stays out of the capture, as in the read of check 4.
      rc=0
      out="$(kubectl get csidriver nfs.csi.k8s.io --ignore-not-found \
        -o 'jsonpath={.spec.volumeLifecycleModes}')" || rc=$?
      if [[ ${rc} -ne 0 ]]; then
        log "ERROR: cannot read CSIDriver/nfs.csi.k8s.io (kubectl's error is above)."
        exit 1
      fi
      if [[ "${out}" != *Ephemeral* ]]; then
        log "ERROR: ${OVERLAY_ROOT}/controlplane puts the Cinder backends ${nfs_backends} on NFS,"
        log "       which the cinder pods mount as inline nfs.csi.k8s.io volumes, but the cluster"
        log "       has no CSIDriver/nfs.csi.k8s.io with the Ephemeral lifecycle mode"
        log "       (volumeLifecycleModes: '${out}'). Install that driver with the mode, or,"
        log "       on a cluster without one, rerun with WITH_NFS=true, which installs it."
        exit 1
      fi
      log "NFS CSI driver      : nfs.csi.k8s.io ${out}"
    fi
  fi

  if [[ -n "${PUBLIC_SOURCE_RANGES}" ]]; then
    resolve_public_source_ranges
  fi
}

# ---------------------------------------------------------------------------
# resolve_nfs_node_network NODES_JSON — Set NFS_NODE_NETWORK, the CIDR the
# overlay's nfs/client-policy.yaml admits to the NFS server's port 2049.
#
# Check 5 of check_external_cluster. The NFS clients, csi-nfs-node and
# nova-compute, are host-network pods, so the policy names the node network.
# No overlay value carries it: it is read from data.nodeNetwork of the
# ConfigMap kube-system/shoot-info, which Gardener writes into every shoot. An
# overlay for a cluster without that ConfigMap ships no client-policy.yaml.
#
# Aborts when the ConfigMap cannot be read or names no IPv4 CIDR, and when a
# node of NODES_JSON (`kubectl get nodes -o json`) has no IPv4 InternalIP
# inside the network: the policy would drop that node's mounts, which shows
# only later, as a pod that hangs in ContainerCreating.
# ---------------------------------------------------------------------------
resolve_nfs_node_network() {
  local nodes_json="$1" rc=0

  # An absent ConfigMap prints nothing under --ignore-not-found, and stderr
  # stays out of the capture, as in the CSIDriver read above.
  NFS_NODE_NETWORK="$(kubectl get configmap shoot-info -n kube-system --ignore-not-found \
    -o 'jsonpath={.data.nodeNetwork}')" || rc=$?
  if [[ ${rc} -ne 0 ]]; then
    log "ERROR: cannot read ConfigMap kube-system/shoot-info (kubectl's error is above)."
    exit 1
  fi
  if [[ ! "${NFS_NODE_NETWORK}" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}/([0-9]|[12][0-9]|3[0-2])$ ]]; then
    log "ERROR: ConfigMap kube-system/shoot-info names no IPv4 node network"
    log "       (data.nodeNetwork: '${NFS_NODE_NETWORK}'). ${OVERLAY_ROOT}/nfs/client-policy.yaml"
    log "       admits that network to the NFS server, and nothing else names it."
    exit 1
  fi

  local outside
  outside="$(jq -r --arg cidr "${NFS_NODE_NETWORK}" '
    def ipnum: split(".") | map(tonumber) | .[0] * 16777216 + .[1] * 65536 + .[2] * 256 + .[3];
    ($cidr | split("/")) as [$network, $length]
    | pow(2; 32 - ($length | tonumber)) as $size
    | [.items[]
       | .metadata.name as $name
       | [.status.addresses[]? | select(.type == "InternalIP") | .address
          | select(test("^[0-9]+(\\.[0-9]+){3}$"))] as $ips
       | select(($ips | length) == 0
                or any($ips[]; ((ipnum / $size) | floor) != ((($network | ipnum) / $size) | floor)))
       | "\($name) (\(if ($ips | length) == 0 then "no IPv4 InternalIP" else ($ips | join(",")) end))"]
    | join(" ")' <<<"${nodes_json}")" || rc=$?
  if [[ ${rc} -ne 0 ]]; then
    log "ERROR: cannot read the nodes' InternalIPs (jq's error is above)."
    exit 1
  fi
  if [[ -n "${outside}" ]]; then
    log "ERROR: not every node lies in the node network ${NFS_NODE_NETWORK} of ConfigMap"
    log "       kube-system/shoot-info: ${outside}."
    log "       ${OVERLAY_ROOT}/nfs/client-policy.yaml admits only that network to the NFS"
    log "       server, so these nodes could not mount a share."
    exit 1
  fi
  log "NFS client network  : ${NFS_NODE_NETWORK}"
}

# ---------------------------------------------------------------------------
# resolve_public_source_ranges — Set PUBLIC_SOURCE_RANGES_RESOLVED, the
# loadBalancerSourceRanges Step 5 writes into the EnvoyProxy envoy-public:
# PUBLIC_SOURCE_RANGES, then the pod and node networks of the ConfigMap
# kube-system/shoot-info, each once, one per line.
#
# Check 7 of check_external_cluster, under PUBLIC_SOURCE_RANGES alone. kube-proxy
# checks the ranges for every client of the address, a pod or a host-network
# pod inside the cluster included, and the lab's pods reach the public
# hostnames through that address as well. A probe on newforge on 2026-11-02
# timed out from both kinds of pod until the two networks were in the list. The
# ConfigMap carries both as lists (data.podNetworks, data.nodeNetworks) and as
# single values (data.podNetwork, data.nodeNetwork); all four are read.
#
# Aborts when the ConfigMap cannot be read, is absent, or names a network that
# is no IPv4 CIDR, or no pod or no node network: the in-cluster clients would
# time out without a word.
# ---------------------------------------------------------------------------
resolve_public_source_ranges() {
  local rc=0 shoot_info
  # An absent ConfigMap prints nothing under --ignore-not-found, and stderr
  # stays out of the capture, as in resolve_nfs_node_network.
  shoot_info="$(kubectl get configmap shoot-info -n kube-system --ignore-not-found -o json)" || rc=$?
  if [[ ${rc} -ne 0 ]]; then
    log "ERROR: cannot read ConfigMap kube-system/shoot-info (kubectl's error is above)."
    exit 1
  fi
  if [[ -z "${shoot_info}" ]]; then
    log "ERROR: PUBLIC_SOURCE_RANGES needs the pod and node networks of the Gardener ConfigMap"
    log "       kube-system/shoot-info, which this cluster does not have: kube-proxy would drop"
    log "       the cluster's own pods that dial the Gateway's address. Deploy without"
    log "       PUBLIC_SOURCE_RANGES."
    exit 1
  fi

  local pod_networks node_networks network
  pod_networks="$(jq -r '[.data.podNetworks, .data.podNetwork] | map(select(. != null)) | join(",")' <<<"${shoot_info}")"
  node_networks="$(jq -r '[.data.nodeNetworks, .data.nodeNetwork] | map(select(. != null)) | join(",")' <<<"${shoot_info}")"
  if [[ -z "$(split_ranges "${pod_networks}")" || -z "$(split_ranges "${node_networks}")" ]]; then
    log "ERROR: ConfigMap kube-system/shoot-info names no pod network or no node network"
    log "       (pod: '${pod_networks}', node: '${node_networks}'); PUBLIC_SOURCE_RANGES needs both."
    exit 1
  fi
  while IFS= read -r network; do
    if ! valid_ipv4_cidr "${network}"; then
      log "ERROR: ConfigMap kube-system/shoot-info names '${network}' as a pod or node network,"
      log "       which is no IPv4 CIDR."
      exit 1
    fi
  done < <(split_ranges "${pod_networks},${node_networks}")

  PUBLIC_SOURCE_RANGES_RESOLVED="$(split_ranges "${PUBLIC_SOURCE_RANGES},${pod_networks},${node_networks}" |
    awk '!seen[$0]++')"
  log "Gateway sources     : $(tr '\n' ' ' <<<"${PUBLIC_SOURCE_RANGES_RESOLVED}")(PUBLIC_SOURCE_RANGES and the shoot's pod and node networks)"
}

# ---------------------------------------------------------------------------
# apply_nfs_client_policy — Apply the overlay's nfs/client-policy.yaml, the
# NetworkPolicy that admits only the nodes to the NFS server, with
# NFS_NODE_NETWORK in place of the template's placeholder NODE_NETWORK.
#
# Runs in Step 3 under EXTERNAL_CLUSTER=true WITH_NFS=true, before the overlay's
# nfs/ is applied; resolve_nfs_node_network set the value in Step 1.
# ---------------------------------------------------------------------------
apply_nfs_client_policy() {
  sed "s|cidr: NODE_NETWORK\$|cidr: ${NFS_NODE_NETWORK}|" "${OVERLAY_ROOT}/nfs/client-policy.yaml" |
    kubectl apply -f -
  log "NFS client policy ${OVERLAY_ROOT}/nfs/client-policy.yaml applied for ${NFS_NODE_NETWORK}."
}

# ---------------------------------------------------------------------------
# load_host_kernel_modules PURPOSE MODULE... — Ensure the given kernel modules
# on the host, best-effort.
#
# Kind nodes share the host kernel, so a module a workload needs inside the
# cluster has to be loaded outside it. Every runtime failure is logged and
# swallowed: the load is skipped on non-Linux and without root or passwordless
# sudo, and a failing modprobe or apt-get only warns. PURPOSE names the caller
# in those log lines. The one non-zero return is the argument-count guard,
# which reports a caller bug, not a host condition.
# ---------------------------------------------------------------------------
load_host_kernel_modules() {
  if [[ $# -lt 2 ]]; then
    log "ERROR: load_host_kernel_modules needs a purpose and at least one module."
    return 1
  fi

  local purpose="$1"
  local modules=("${@:2}")

  if [[ "$(uname -s)" != "Linux" ]]; then
    log "Non-Linux host — skipping kernel-module load (${purpose} runs in the Linux VM kernel)."
    return 0
  fi

  local sudo_cmd=()
  if [[ "$(id -u)" -ne 0 ]]; then
    if sudo -n true 2>/dev/null; then
      sudo_cmd=(sudo -n)
    else
      log "WARNING: not root and no passwordless sudo — skipping kernel-module load; ${purpose} may fail."
      return 0
    fi
  fi

  log "Loading kernel modules for ${purpose}: ${modules[*]}"

  local missing=()
  local mod err
  for mod in "${modules[@]}"; do
    if [[ -d "/sys/module/${mod}" ]]; then
      continue
    fi
    if err=$("${sudo_cmd[@]}" modprobe "${mod}" 2>&1); then
      continue
    fi
    log "modprobe ${mod} failed: ${err}"
    missing+=("${mod}")
  done

  if [[ ${#missing[@]} -eq 0 ]]; then
    return 0
  fi

  # Ubuntu cloud images commonly omit linux-modules-extra, which ships ip_set,
  # xt_set and friends. Install it on demand and retry the modules that failed.
  if ! command -v apt-get &>/dev/null; then
    log "WARNING: modules missing and apt-get unavailable — ${purpose} tests may fail: ${missing[*]}"
    return 0
  fi

  local kver extra_pkg
  kver="$(uname -r)"
  extra_pkg="linux-modules-extra-${kver}"
  log "Installing ${extra_pkg} to provide missing modules: ${missing[*]}"
  if ! "${sudo_cmd[@]}" apt-get update -qq; then
    log "WARNING: apt-get update failed — ${purpose} tests may fail."
    return 0
  fi
  if ! "${sudo_cmd[@]}" apt-get install -y -qq "${extra_pkg}"; then
    log "WARNING: apt-get install ${extra_pkg} failed — ${purpose} tests may fail."
    return 0
  fi

  local still_missing=()
  for mod in "${missing[@]}"; do
    if [[ -d "/sys/module/${mod}" ]]; then
      continue
    fi
    if err=$("${sudo_cmd[@]}" modprobe "${mod}" 2>&1); then
      continue
    fi
    log "modprobe ${mod} still failed after installing ${extra_pkg}: ${err}"
    still_missing+=("${mod}")
  done

  if [[ ${#still_missing[@]} -ne 0 ]]; then
    log "WARNING: kernel modules still missing after retry — ${purpose} tests may fail: ${still_missing[*]}"
  fi
}

# ---------------------------------------------------------------------------
# load_chaos_mesh_kernel_modules — Ensure NetworkChaos prerequisites on the host.
#
# The kind mode's module load. chaos-mesh's NetworkChaos uses ipset/iptables/tc
# inside the target pod's network namespace via nsenter. The underlying kernel
# modules must be loaded on the host kernel (Kind nodes share it), otherwise
# chaos-daemon fails with "unable to flush ip sets for pod …" and AllInjected
# stays False. Under EXTERNAL_CLUSTER=true main() does not call it: the
# DaemonSet chaos-mesh-modules of the overlay's chaos-mesh/ loads the same
# list on the nodes (deploy/overlays/metal-stack/chaos-mesh/modules-daemonset.yaml);
# change both together.
#
# Best-effort: skipped on non-Linux, and on Linux we warn but don't abort if
# modprobe is unavailable or fails — PodChaos-only flows still work.
# ---------------------------------------------------------------------------
load_chaos_mesh_kernel_modules() {
  # ip_set_hash_ip is the on-disk module name for the ipset hash:ip type; loading
  # it is enough — chaos-mesh only needs hash:net in practice, which is provided
  # by the same linux-modules-extra package. Keep the list aligned with what
  # chaos-daemon actually invokes via ipset/tc.
  load_host_kernel_modules "chaos-mesh NetworkChaos" ip_set ip_set_hash_ip ip_set_hash_net xt_set sch_netem sch_tbf
}

# ---------------------------------------------------------------------------
# load_ovn_kernel_modules — Ensure the OVN chassis prerequisites on the host.
#
# ovn-controller programs the Open vSwitch datapath and terminates the Geneve
# tunnels on the node it runs on; both need their module in the host kernel.
# Best-effort, like every caller of load_host_kernel_modules.
# ---------------------------------------------------------------------------
load_ovn_kernel_modules() {
  load_host_kernel_modules "OVN chassis (Open vSwitch datapath and Geneve tunnels)" openvswitch geneve
}

# ---------------------------------------------------------------------------
# load_nfs_kernel_modules — Ensure the NFS client prerequisites on the host.
#
# The kind mode's module load. The csi-driver-nfs node plugin mounts the
# exports through the host kernel's NFS client, which needs nfs and nfsv4. The
# in-cluster server is NFS-Ganesha, a userspace server, and needs no module.
# Under EXTERNAL_CLUSTER=true main() does not call it: this script then runs on
# a workstation, and the pods of the overlay's nfs/ load the modules on the
# nodes.
#
# Best-effort, like every caller of load_host_kernel_modules. The Step 3
# rollout wait on the server is the hard gate.
# ---------------------------------------------------------------------------
load_nfs_kernel_modules() {
  load_host_kernel_modules "NFS client (nfs and nfsv4 for the csi-driver-nfs node plugin)" nfs nfsv4
}

# ---------------------------------------------------------------------------
# enable_operator_servicemonitor RELEASE NAMESPACE [TIMEOUT] — Toggle the given
# operator chart's `monitoring.serviceMonitor.enabled` value to true so the
# kube-prometheus-stack Prometheus instance can scrape the operator metrics
# endpoint via the rendered ServiceMonitor. Used for every self-built service
# operator.
#
# Callable only when WITH_PROMETHEUS=true. Patches spec.values via
# strategic-merge so any other values set on the HelmRelease (including the
# kind-base suspend patch) are preserved.
#
# DECISION: handle suspended HelmRelease in kind
# Ambiguity: deploy/bases/devstack/base/kustomization.yaml suspends the operator
#   HelmReleases so CI can `helm install` them manually with a locally built
#   image (and the ControlPlane path un-suspends them). A suspended HelmRelease
#   never reconciles, so a wait-for-Ready against it would always time out.
# Chose: patch spec.values regardless of suspend state, then read the current
#   spec.suspend; skip the wait when suspended (logging the rationale) and
#   wait for Ready otherwise. The patch remains durable: when ci-deploy-
#   operator.sh later installs the chart, its callers can read the value, and
#   if the suspend patch is removed the HelmRelease will reconcile on the new
#   values without further action.
# Reason: matches the task contract literally for non-kind callers while
#   keeping the kind path green; the suspend semantics are owned by Flux, not
#   by this script.
# ---------------------------------------------------------------------------
enable_operator_servicemonitor() {
  local release="$1"
  local namespace="$2"
  local timeout="${3:-${HELMRELEASE_TIMEOUT}}"

  log "Enabling ${release} ServiceMonitor..."
  kubectl patch helmrelease "${release}" -n "${namespace}" --type=merge \
    -p '{"spec":{"values":{"monitoring":{"serviceMonitor":{"enabled":true}}}}}'

  local suspended
  suspended=$(kubectl get helmrelease "${release}" -n "${namespace}" \
    -o jsonpath='{.spec.suspend}' 2>/dev/null || true)
  if [[ "${suspended}" == "true" ]]; then
    log "${release} HelmRelease is suspended (kind base patch); skipping reconcile wait."
    log "  spec.values patch is durable — re-enable Flux management or run ci-deploy-operator.sh"
    log "  with monitoring.serviceMonitor.enabled=true to render the ServiceMonitor."
    return 0
  fi

  wait_for_helmreleases "${timeout}" "${release}"
  log "${release} HelmRelease reconciled with monitoring.serviceMonitor.enabled=true."
}

# ---------------------------------------------------------------------------
# openbao_kube_exec — Execute a command inside the openbao-0 pod.
# Does NOT pass BAO_TOKEN (used for init/unseal before the token exists).
# ---------------------------------------------------------------------------
openbao_kube_exec() {
  kubectl exec -n "${OPENBAO_NAMESPACE}" openbao-0 -- \
    env BAO_ADDR="${BAO_ADDR}" VAULT_CACERT="${VAULT_CACERT}" VAULT_CLIENT_CERT="${VAULT_CLIENT_CERT}" VAULT_CLIENT_KEY="${VAULT_CLIENT_KEY}" "$@"
}

# ---------------------------------------------------------------------------
# openbao_kube_exec_stdin — Like openbao_kube_exec but with stdin forwarding
# (-i), so secret material can be piped in instead of passed as an argument.
# An argument is readable in two places: kubectl encodes every element of the
# remote command as a repeated `command=` query parameter and the API server
# records that request URI in its audit log, and inside the container the
# expanded argument sits in /proc/<pid>/cmdline for as long as the call runs.
# ---------------------------------------------------------------------------
openbao_kube_exec_stdin() {
  kubectl exec -i -n "${OPENBAO_NAMESPACE}" openbao-0 -- \
    env BAO_ADDR="${BAO_ADDR}" VAULT_CACERT="${VAULT_CACERT}" VAULT_CLIENT_CERT="${VAULT_CLIENT_CERT}" VAULT_CLIENT_KEY="${VAULT_CLIENT_KEY}" "$@"
}

# ---------------------------------------------------------------------------
# openbao_init_unseal — Initialize and unseal openbao-0 (single replica).
#
# The production init-unseal.sh hardcodes 3 replicas (HA mode) but the kind
# cluster runs only 1 replica. Rather than modifying the production script,
# we perform initialization and unsealing inline for just openbao-0.
# ---------------------------------------------------------------------------
openbao_init_unseal() {
  log "--- OpenBao Init & Unseal (single-replica mode) ---"

  # Wait for the OpenBao server to become reachable inside the pod.
  # The pod may be Running but the bao server needs a few seconds to start
  # listening on its port.
  local status_json=""
  local retries=30
  for i in $(seq 1 "${retries}"); do
    status_json=$(openbao_kube_exec bao status -format=json 2>/dev/null) || true
    if [[ -n "${status_json}" ]]; then
      break
    fi
    log "  Waiting for OpenBao server to become reachable (attempt ${i}/${retries})..."
    sleep 5
  done

  if [[ -z "${status_json}" ]]; then
    log "ERROR: Could not reach openbao-0 after ${retries} attempts."
    exit 1
  fi

  local initialized
  initialized=$(echo "${status_json}" | jq -r '.initialized') || true

  if [[ "${initialized}" == "true" ]]; then
    log "OpenBao is already initialized. Skipping initialization."
  else
    log "Initializing OpenBao (key-shares=${KEY_SHARES}, key-threshold=${KEY_THRESHOLD})..."

    local init_output
    init_output=$(openbao_kube_exec \
      bao operator init \
        -key-shares="${KEY_SHARES}" \
        -key-threshold="${KEY_THRESHOLD}" \
        -format=json)

    log "Initialization successful. Storing init output in Secret ${OPENBAO_NAMESPACE}/${SECRET_NAME}..."

    local encoded
    encoded=$(echo -n "${init_output}" | base64 | tr -d '\n')
    cat <<EOF | kubectl apply -f -
apiVersion: v1
kind: Secret
metadata:
  name: ${SECRET_NAME}
  namespace: ${OPENBAO_NAMESPACE}
type: Opaque
data:
  init-output: ${encoded}
EOF

    log "Secret ${OPENBAO_NAMESPACE}/${SECRET_NAME} created."
  fi

  # Check seal status and unseal if needed.
  local rc=0
  status_json=$(openbao_kube_exec bao status -format=json 2>/dev/null) || rc=$?

  if [[ "${rc}" -eq 0 ]]; then
    log "openbao-0 is already unsealed. Skipping unseal."
    return 0
  fi

  log "Unsealing openbao-0..."

  local init_output
  init_output=$(kubectl get secret "${SECRET_NAME}" \
    -n "${OPENBAO_NAMESPACE}" \
    -o jsonpath='{.data.init-output}' | base64 -d)

  # `bao operator unseal` takes the share only from an argument or an
  # interactive terminal prompt, so the share goes to sys/unseal instead:
  # `key=-` tells `bao write` to read the value from stdin, keeping it out of
  # both argv copies openbao_kube_exec_stdin describes. printf is a bash
  # builtin, so the share never reaches a local argv either.
  local i
  for i in $(seq 0 $(( KEY_THRESHOLD - 1 ))); do
    local key
    key=$(echo "${init_output}" | jq -r ".unseal_keys_b64[${i}]")
    printf '%s' "${key}" | openbao_kube_exec_stdin bao write sys/unseal key=- > /dev/null
    log "  Applied unseal key $((i + 1))/${KEY_THRESHOLD} to openbao-0."
  done

  log "openbao-0 unsealed successfully."
}

# ---------------------------------------------------------------------------
# openbao_bootstrap — Run the 4 remaining bootstrap scripts against openbao-0.
#
# These scripts all operate against openbao-0 only (via common.sh's bao_exec),
# so they work correctly in single-replica mode.
# ---------------------------------------------------------------------------
openbao_bootstrap() {
  log "--- OpenBao Bootstrap ---"

  # Extract root token from the init-keys Secret.
  export BAO_TOKEN
  # Ensure the root token is scrubbed from the environment on any exit path
  # (success, set -e failure, or signal), not only on success.
  trap 'unset BAO_TOKEN' EXIT
  BAO_TOKEN=$(kubectl get secret "${SECRET_NAME}" -n "${OPENBAO_NAMESPACE}" \
    -o jsonpath='{.data.init-output}' | base64 -d | jq -r '.root_token')

  if [[ -z "${BAO_TOKEN}" || "${BAO_TOKEN}" == "null" ]]; then
    log "ERROR: Could not extract root token from ${OPENBAO_NAMESPACE}/${SECRET_NAME}."
    exit 1
  fi

  log "Root token extracted. Running bootstrap scripts..."

  local bootstrap_dir="${REPO_ROOT}/deploy/bases/shared-openbao/bootstrap"
  local scripts=(
    setup-secret-engines.sh
    setup-auth.sh
    setup-policies.sh
    write-bootstrap-secrets.sh
  )

  for script in "${scripts[@]}"; do
    local script_path="${bootstrap_dir}/${script}"
    if [[ ! -x "${script_path}" ]]; then
      log "ERROR: Bootstrap script not found or not executable: ${script_path}"
      exit 1
    fi
    log "Running ${script}..."
    bash "${script_path}"
    log "${script} completed."
  done

  unset BAO_TOKEN
  log "All bootstrap scripts completed."
}

# ---------------------------------------------------------------------------
# openbao_onboard_database_tenant — Provision the OpenBao database-engine
# connection + per-tenant role for a managed ControlPlane, once its MariaDB is
# Ready. This is the stage-(b) tenant-onboarding step (#439): managed-mode
# Keystone draws engine-issued credentials from database/mariadb/creds/keystone-
# <ns>-<cp>, which only exist after setup-database-tenant.sh configures the role.
# setup-database-tenant.sh ALSO provisions the engine connection+role pair of
# every SERVICE_TENANTS row (database/mariadb/creds/<role>-<ns>; nova has two
# rows, nova-api and nova-cell) whose service the ControlPlane declares on the
# shared managed database, so this single call onboards every service tenant.
#
# Arguments:
#   $1 — ControlPlane namespace
#   $2 — ControlPlane name
#   $3 — MariaDB CR name (optional, default openstack-db)
# ---------------------------------------------------------------------------
openbao_onboard_database_tenant() {
  local cp_ns="$1"
  local cp_name="$2"
  local mariadb_name="${3:-openstack-db}"

  log "--- Onboarding OpenBao database-engine tenant '${cp_ns}/${cp_name}' ---"

  # Wait on the MariaDB in EVERY namespace setup-database-tenant.sh will read a
  # root credential from, not just the ControlPlane's. Each service leg of that
  # script resolves its own service namespace and hard-exits when that namespace's
  # MariaDB root Secret is missing, so a ControlPlane that places Keystone or any
  # SERVICE_TENANTS service in a namespace of its own provisions a SECOND
  # openstack-db there on an independent timeline. Waiting only on the
  # ControlPlane's namespace lets the Keystone leg succeed and the Glance leg
  # exit 1 — a partially applied onboarding, with the operator already primed to
  # flip Glance to Dynamic.
  #
  # The namespaces are resolved from the live CR with the same defaults the
  # operator projects (an unset namespace block means the ControlPlane's own) and
  # under the same conditions the script applies, so the wait set matches the read
  # set exactly. tests/unit/hack/deploy_infra_tenant_wait_set.bats pins the loop
  # below against the spec-service column of SERVICE_TENANTS, so a service added
  # to that table without a wait here fails the shell unit tests. The Glance leg
  # in particular is SKIPPED for a dedicated glance database (Static-only, no
  # engine role), which also has its own clusterRef name — waiting for the shared
  # one in that namespace would block until timeout.
  #
  # Seeded with the ControlPlane's own namespace (the default every unset service
  # namespace resolves to), which also keeps the dedup test below from expanding
  # an empty array under `set -u`.
  local svc_ns_list=("${cp_ns}")
  local ns candidates=()

  # One read of the CR; a present block counts even when empty ({}), and a
  # present dedicatedBackingServices.database, even empty, skips the service.
  # An unreadable CR fails here, as setup-database-tenant.sh does: an empty spec
  # would shrink the wait set to the ControlPlane's namespace and bring back the
  # partial onboarding above, or time out on a MariaDB no CR will project.
  local cp_json
  if ! cp_json="$(kubectl get controlplane "${cp_name}" -n "${cp_ns}" -o json)"; then
    log "ERROR: ControlPlane '${cp_name}' not found in namespace '${cp_ns}' (or the cluster is unreachable); cannot resolve the MariaDB wait set."
    exit 1
  fi

  candidates+=("$(jq -r '.spec.services.keystone.namespace.name // empty' <<<"${cp_json}")")

  local svc
  for svc in glance placement barbican neutron cinder nova; do
    if jq -e --arg s "${svc}" \
        '.spec.services[$s] != null and .spec.services[$s].dedicatedBackingServices.database == null' \
        <<<"${cp_json}" >/dev/null; then
      candidates+=("$(jq -r --arg s "${svc}" '.spec.services[$s].namespace.name // empty' <<<"${cp_json}")")
    fi
  done

  for ns in "${candidates[@]}"; do
    [[ -z "${ns}" ]] && continue
    if [[ ! " ${svc_ns_list[*]} " == *" ${ns} "* ]]; then
      svc_ns_list+=("${ns}")
    fi
  done

  # The ControlPlane projects the MariaDB after it reconciles; wait for the CR to
  # appear before waiting on its Ready condition (kubectl wait errors on a
  # not-yet-existent resource).
  local i
  for ns in "${svc_ns_list[@]}"; do
    log "Waiting for MariaDB '${mariadb_name}' to be projected in namespace '${ns}'..."
    for i in $(seq 1 30); do
      if kubectl get "mariadb/${mariadb_name}" -n "${ns}" >/dev/null 2>&1; then
        break
      fi
      sleep 10
    done
    log "Waiting for MariaDB '${mariadb_name}' in namespace '${ns}' to become Ready..."
    if ! kubectl wait "mariadb/${mariadb_name}" -n "${ns}" \
      --for=condition=Ready --timeout="${POD_TIMEOUT}s"; then
      log "ERROR: MariaDB '${mariadb_name}' in namespace '${ns}' did not become Ready; cannot onboard the database-engine tenant."
      exit 1
    fi
  done

  export BAO_TOKEN
  trap 'unset BAO_TOKEN' EXIT
  BAO_TOKEN=$(kubectl get secret "${SECRET_NAME}" -n "${OPENBAO_NAMESPACE}" \
    -o jsonpath='{.data.init-output}' | base64 -d | jq -r '.root_token')
  if [[ -z "${BAO_TOKEN}" || "${BAO_TOKEN}" == "null" ]]; then
    log "ERROR: Could not extract root token from ${OPENBAO_NAMESPACE}/${SECRET_NAME}."
    exit 1
  fi

  local tenant_script="${REPO_ROOT}/deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh"
  log "Running setup-database-tenant.sh ${cp_ns} ${cp_name}..."
  bash "${tenant_script}" "${cp_ns}" "${cp_name}"
  unset BAO_TOKEN
  log "Database-engine tenant '${cp_ns}/${cp_name}' onboarded."
}

# ---------------------------------------------------------------------------
# resolve_api_server_egress — Derive the proving OpenBao instance's API-server
# egress from EndpointSlice default/kubernetes.
#
# The openbao-operator's default-deny NetworkPolicy derives its API-server egress
# from the in-cluster service VIP on port 443. kindnet enforces egress against the
# POST-DNAT destination from kind 0.32 onwards, so that rule never matches: the
# packet it inspects is addressed to the API server's own endpoint on 6443. The
# instance then loses the API server, raft auto-join times out, self-init never
# completes, and the partial raft state wedges every later initialization attempt
# (recoverable only by deleting the CR AND its PVC).
#
# spec.network.apiServerEndpointIPs is the operator's remedy, but the operator
# renders the rule for those addresses on port 6443 and no other. Behind Gardener's
# apiserver-proxy the slice publishes port 443, so the addresses alone allow
# nothing there. The port is therefore read from the same slice and rendered into
# spec.network.egressRules, one /32 (or /128) rule per address. On kind the port
# is 6443 and the rules duplicate the operator's own. apiServerEndpointIPs stays
# because the operator's APIServerNetworkReady condition keys on it.
#
# The addresses are read rather than hardcoded because a kind node address does
# not survive a cluster re-creation. EndpointSlice default/kubernetes is where
# kube-apiserver publishes them itself, so it needs no controller-manager and
# exists on every conformant cluster.
#
# Sets API_SERVER_ENDPOINT_IPS and API_SERVER_EGRESS_RULES (JSON arrays) and
# API_SERVER_PORT. Exits 1, before anything is patched, when the slice cannot be
# read (kubectl's error is printed above the abort), carries no address, or
# carries no port.
# ---------------------------------------------------------------------------
resolve_api_server_egress() {
  local slice=""
  API_SERVER_ENDPOINT_IPS=""
  # stderr is not captured: a kubectl warning would corrupt the JSON, and on a
  # failure the error lands in the transcript right above the abort.
  if slice="$(kubectl get endpointslice kubernetes -n default -o json)"; then
    API_SERVER_ENDPOINT_IPS="$(jq -c '[.endpoints[]?.addresses[]?] | unique' <<<"${slice}")" ||
      API_SERVER_ENDPOINT_IPS=""
  else
    log "ERROR: kubectl could not read EndpointSlice default/kubernetes (see its error above)."
  fi
  if [[ -z "${API_SERVER_ENDPOINT_IPS}" || "${API_SERVER_ENDPOINT_IPS}" == "[]" ]]; then
    log "ERROR: no API server address in EndpointSlice default/kubernetes."
    log "       The OpenBao instance's NetworkPolicy would deny its API-server"
    log "       egress, wedging the raft store on first initialization. Aborting"
    log "       rather than un-pausing the instance into that state."
    exit 1
  fi

  API_SERVER_PORT="$(jq -r '[.ports[]?.port | select(. != null)] | first // empty' <<<"${slice}")"
  if [[ -z "${API_SERVER_PORT}" ]]; then
    log "ERROR: EndpointSlice default/kubernetes carries no port; the OpenBao instance's egress rule cannot be rendered."
    exit 1
  fi

  API_SERVER_EGRESS_RULES="$(jq -nc --argjson ips "${API_SERVER_ENDPOINT_IPS}" --argjson port "${API_SERVER_PORT}" \
    '[$ips[] | {to: [{ipBlock: {cidr: (. + (if contains(":") then "/128" else "/32" end))}}], ports: [{protocol: "TCP", port: $port}]}]')"
}

# ---------------------------------------------------------------------------
# warn_unused_kind_config REASON — Report that KIND_CONFIG had no effect.
#
# render_kind_config runs on exactly one of the three Step-1 branches, the one
# that creates the cluster. On the other two a non-default KIND_CONFIG changes
# nothing, while the startup banner still prints it. A developer who reruns
# `make deploy-infra` with KIND_CONFIG=hack/kind-config-multinode.yaml without
# tearing the single-node cluster down first would otherwise read the banner as
# confirmation and go looking for the missing second DaemonSet pod in the
# operator.
#
# The comparison resolves KIND_CONFIG first. The default is absolute
# (${SCRIPT_DIR}/kind-config.yaml) while the documented way to set the variable
# is a repository-relative path, so a raw string compare fires the warning on
# `KIND_CONFIG=hack/kind-config.yaml` — the default itself, named the way the
# docs name it. A warning on the default is the one thing that would teach a
# developer to skip it.
#
# Arguments:
#   $1 — why the config is being ignored, spliced into the warning
# ---------------------------------------------------------------------------
warn_unused_kind_config() {
  local reason="$1"
  local resolved="${KIND_CONFIG}"

  # A path that does not exist stays as it is: this branch never reads the file,
  # so an unresolvable value is still worth naming in the warning.
  #
  # CDPATH is cleared for the `cd`: a developer who exports one in their profile
  # would otherwise have a relative KIND_CONFIG resolved against a CDPATH entry
  # instead of the working directory, and `cd` echoes the directory it landed in
  # whenever it found it that way — two lines in the substitution, so the
  # comparison below fails and the warning fires on the default.
  if [[ -e "${KIND_CONFIG}" ]]; then
    resolved="$(CDPATH='' cd -- "$(dirname -- "${KIND_CONFIG}")" && pwd)/$(basename -- "${KIND_CONFIG}")"
  fi

  if [[ "${resolved}" != "${SCRIPT_DIR}/kind-config.yaml" ]]; then
    log "WARNING: KIND_CONFIG='${KIND_CONFIG}' is ignored — ${reason}. The cluster keeps the config it was created with; pass this one to whatever creates it (in CI that is the helm/kind-action step's 'config:' input), or tear the cluster down first."
  fi
}

# ---------------------------------------------------------------------------
# render_kind_config — Produce the kind-config YAML that `kind create cluster`
# should consume, applying the `KIND_HOST_PORT` override and/or the
# WITH_REGISTRY_CACHE containerd registry-mirror patch when requested.
#
# The source file is `KIND_CONFIG` (default hack/kind-config.yaml; set it to
# hack/kind-config-multinode.yaml for a cluster with two workers). It is read,
# never written: every transform lands in the destination copy.
#
# When neither knob is active (`KIND_HOST_PORT == 443` and
# WITH_REGISTRY_CACHE != true — the default), the source file is copied
# verbatim, with no `yq` dependency at runtime. hack/ci-create-kind-cluster.sh
# calls this function only under WITH_REGISTRY_CACHE=true; every other CI job
# hands its kind config to kind byte-for-byte unchanged.
#
# Otherwise `yq` is required and the applicable transforms are layered onto a
# copy of the source file:
#   - KIND_HOST_PORT override: rewrite the single `nodes[0].extraPortMappings[]`
#     entry whose `hostPort` is 443, leaving `containerPort` (31443), `protocol`
#     (TCP), and `listenAddress` (127.0.0.1) untouched. The Envoy proxy NodePort
#     and the Gateway listener port are intentionally unaffected — only the
#     host-side binding moves to a non-privileged port.
#   - WITH_REGISTRY_CACHE: append a `containerdConfigPatches` entry that sets the
#     CRI registry `config_path` to /etc/containerd/certs.d, the ONLY way
#     containerd resolves an unmodified `ghcr.io/…` ref to a mirror. This must be
#     set at cluster-creation time (containerd reads config.toml at startup);
#     wire_node_registry_mirror then drops the per-host hosts.toml files, which
#     containerd re-reads per pull. Keeping the patch out of the checked-in file
#     and only in this rendered tempfile is what leaves every cluster created
#     without the flag, in CI and locally, unaffected.
#
# Arguments:
#   $1 — destination path for the rendered config
# Errors:
#   - exits 1 if KIND_CONFIG does not exist or is not readable
#   - exits 1 if KIND_HOST_PORT is not a positive integer in [1, 65535]
#   - exits 1 if `yq` is required (either transform) but not on PATH, or is
#     not mikefarah/yq v4.40.1 or newer
# ---------------------------------------------------------------------------
render_kind_config() {
  local out_path="$1"
  local src="${KIND_CONFIG}"

  if [[ ! -r "${KIND_CONFIG}" ]]; then
    log "ERROR: KIND_CONFIG='${KIND_CONFIG}' does not exist or is not readable."
    exit 1
  fi

  if [[ ! "${KIND_HOST_PORT}" =~ ^[0-9]+$ ]] \
    || (( KIND_HOST_PORT < 1 || KIND_HOST_PORT > 65535 )); then
    log "ERROR: KIND_HOST_PORT='${KIND_HOST_PORT}' is not a valid TCP port (1-65535)."
    exit 1
  fi

  local need_port=false need_cache=false
  [[ "${KIND_HOST_PORT}" != "443" ]] && need_port=true
  [[ "${WITH_REGISTRY_CACHE}" == "true" ]] && need_cache=true

  if [[ "${need_port}" == "false" && "${need_cache}" == "false" ]]; then
    cp "${src}" "${out_path}"
    return 0
  fi

  if ! command -v yq >/dev/null 2>&1; then
    log "ERROR: rendering the kind config requires 'yq' on PATH (KIND_HOST_PORT override and/or WITH_REGISTRY_CACHE=true)."
    exit 1
  fi
  require_mikefarah_yq

  cp "${src}" "${out_path}"

  if [[ "${need_port}" == "true" ]]; then
    # Select-and-mutate the single hostPort=443 entry; idempotent if the input
    # already uses the override port (yq's `select(... == 443)` matches nothing
    # and the document passes through unchanged).
    KIND_HOST_PORT="${KIND_HOST_PORT}" yq -i \
      '(.nodes[0].extraPortMappings[] | select(.hostPort == 443)).hostPort = (env(KIND_HOST_PORT) | tonumber)' \
      "${out_path}"
  fi

  if [[ "${need_cache}" == "true" ]]; then
    # Append (never replace) so a hypothetical pre-existing patch survives.
    local containerd_patch
    containerd_patch=$'[plugins."io.containerd.grpc.v1.cri".registry]\n  config_path = "/etc/containerd/certs.d"'
    CONTAINERD_PATCH="${containerd_patch}" yq -i \
      '.containerdConfigPatches = ((.containerdConfigPatches // []) + [strenv(CONTAINERD_PATCH)])' \
      "${out_path}"
  fi
}

# render_controlplane_replicas pins the ControlPlane backing-service knobs that
# are set — spec.infrastructure.{database,cache}.replicas and database.storageSize
# from CONTROLPLANE_DB_REPLICAS / CONTROLPLANE_CACHE_REPLICAS /
# CONTROLPLANE_DB_STORAGE — on the CR(s) named ${CONTROLPLANE_NAME} in the given
# manifest file. An unset knob leaves its field to the CR's sizing profile, and
# with no knob set the file is not touched at all. The set values are validated
# first so an invalid footprint is rejected here, before `kubectl apply`, rather
# than by the c5c3 validating webhook after the CR is sent: the replica counts
# must be a positive integer, the database count may not be 2 (a two-node Galera
# cluster cannot hold a quorum — the webhook rejects it), and the storage size
# must match the CRD quantity pattern (digits + Mi/Gi/Ti). A database count above
# 1 also sets spec.sizing.database.antiAffinity to Preferred: the kind clusters
# have fewer schedulable nodes than Galera members, and the default Required
# would leave a member Pending. Returns non-zero on an invalid footprint instead
# of exiting, so the caller decides how to handle it; main() runs under `set -e`,
# so the bare call there still fails the deploy fast.
# Name-scoped to the CR we just (possibly) renamed so a growing overlay is not
# silently rewritten; tonumber keeps the replica values integers (the CRD schema
# types replicas as integer) while storageSize stays a string.
# Extracted from main() so it is unit-testable
# (tests/unit/hack/deploy_infra_controlplane_replicas.bats).
render_controlplane_replicas() {
  local manifest="$1"

  local knob val
  for knob in CONTROLPLANE_DB_REPLICAS CONTROLPLANE_CACHE_REPLICAS; do
    val="${!knob}"
    if [[ -z "${val}" ]]; then
      continue
    fi
    if [[ ! "${val}" =~ ^[0-9]+$ ]] || (( val < 1 )); then
      log "ERROR: ${knob}='${val}' is not a positive integer."
      return 1
    fi
  done
  if [[ -n "${CONTROLPLANE_DB_REPLICAS}" ]] && (( CONTROLPLANE_DB_REPLICAS == 2 )); then
    log "ERROR: CONTROLPLANE_DB_REPLICAS=2 is rejected (Galera needs a quorum); use 1 (standalone) or >=3."
    return 1
  fi
  # Mirror the CRD's storageSize pattern (^[0-9]+(Mi|Gi|Ti)$) so a typo is caught
  # here rather than surfacing as an admission error from the c5c3 webhook. Keep
  # this regex in lockstep with the +kubebuilder:validation:Pattern marker on
  # DatabaseSpec.StorageSize (internal/common/types/types.go) — the CRD field
  # CONTROLPLANE_DB_STORAGE is projected into; if that pattern changes, change
  # this one too.
  if [[ -n "${CONTROLPLANE_DB_STORAGE}" ]] && [[ ! "${CONTROLPLANE_DB_STORAGE}" =~ ^[0-9]+(Mi|Gi|Ti)$ ]]; then
    log "ERROR: CONTROLPLANE_DB_STORAGE='${CONTROLPLANE_DB_STORAGE}' is not a valid quantity (expected digits + Mi/Gi/Ti, e.g. 512Mi)."
    return 1
  fi

  # One assignment per set knob. `with(paths; update)` binds the select clause
  # once and runs the assignments against each matched node, so the CR-scoping
  # predicate is not repeated per field (and cannot drift between them). A
  # select that matches nothing is a no-op, so the rewrite stays idempotent on
  # an already-scaled or unrelated overlay. With no knob set yq never runs, so
  # the manifest stays byte-identical.
  local updates=()
  if [[ -n "${CONTROLPLANE_DB_REPLICAS}" ]]; then
    updates+=('.spec.infrastructure.database.replicas = (strenv(CONTROLPLANE_DB_REPLICAS) | tonumber)')
    if (( CONTROLPLANE_DB_REPLICAS > 1 )); then
      updates+=('.spec.sizing.database.antiAffinity = "Preferred"')
    fi
  fi
  if [[ -n "${CONTROLPLANE_CACHE_REPLICAS}" ]]; then
    updates+=('.spec.infrastructure.cache.replicas = (strenv(CONTROLPLANE_CACHE_REPLICAS) | tonumber)')
  fi
  if [[ -n "${CONTROLPLANE_DB_STORAGE}" ]]; then
    updates+=('.spec.infrastructure.database.storageSize = strenv(CONTROLPLANE_DB_STORAGE)')
  fi
  if (( ${#updates[@]} == 0 )); then
    return 0
  fi
  local joined
  joined="$(printf ' | %s' "${updates[@]}")"
  CONTROLPLANE_DB_REPLICAS="${CONTROLPLANE_DB_REPLICAS}" CONTROLPLANE_CACHE_REPLICAS="${CONTROLPLANE_CACHE_REPLICAS}" CONTROLPLANE_DB_STORAGE="${CONTROLPLANE_DB_STORAGE}" CONTROLPLANE_NAME="${CONTROLPLANE_NAME}" yq -i \
    "with(select(.kind == \"ControlPlane\" and .metadata.name == strenv(CONTROLPLANE_NAME)); ${joined# | })" \
    "${manifest}"
}

# ---------------------------------------------------------------------------
# cap_node_nofile — Cap RLIMIT_NOFILE on every kind node's containerd.
#
# Docker Desktop ships the containerd service with LimitNOFILE=infinity, so pods
# inherit an ~1e9 open-file limit even though the node container itself is capped
# at 1048576. uWSGI (the Keystone API server) allocates a structure proportional
# to the fd count when a worker loads the app, so it immediately tries to
# allocate multiple GiB and is OOM-killed within seconds — regardless of the
# container memory limit (raising it to 512Mi/1Gi/2Gi makes no difference). See
# #546.
#
# We write a systemd drop-in that lowers containerd's LimitNOFILE to
# NODE_NOFILE_LIMIT and restart containerd. This must run BEFORE any workload is
# scheduled: a containerd restart does not change the limit of already-running
# containers, so only pods created afterwards inherit the sane value (the target
# is the fresh-deploy path). Convergent — a node is skipped without a containerd
# restart only when its drop-in AND the limit the running containerd reports are
# both already at NODE_NOFILE_LIMIT, so a healthy same-parameter re-run is
# read-only here while a node whose drop-in was written but whose restart failed
# is retried instead of masked — and best-effort per node: a node that cannot be
# patched logs a warning but does not abort the deploy.
#
# No-op when NODE_NOFILE_LIMIT is empty (opt out on a runtime that already ships
# a sane limit).
# ---------------------------------------------------------------------------
cap_node_nofile() {
  if [[ -z "${NODE_NOFILE_LIMIT}" ]]; then
    log "NODE_NOFILE_LIMIT is empty — skipping containerd RLIMIT_NOFILE cap."
    return 0
  fi

  local nodes
  nodes=$(kind get nodes --name "${CLUSTER_NAME}" 2>/dev/null) || true
  if [[ -z "${nodes}" ]]; then
    log "WARNING: no kind nodes found for cluster '${CLUSTER_NAME}' — skipping RLIMIT_NOFILE cap."
    return 0
  fi

  log "Capping containerd RLIMIT_NOFILE to ${NODE_NOFILE_LIMIT} on kind node(s): ${nodes//$'\n'/ }"

  local restarted=false
  local node
  for node in ${nodes}; do
    # Skip only when BOTH the drop-in on disk AND the limit the running
    # containerd reports are already at the cap. Checking the file alone would
    # permanently mask a prior run whose write succeeded but whose `systemctl
    # restart containerd` failed: the drop-in is on disk, so every later run
    # skips the node while containerd keeps the inherited ~1e9 limit — exactly
    # the #546 OOM-crashloop this function exists to prevent, and unrecoverable
    # by re-running.
    if docker exec "${node}" sh -c '
      grep -qx "LimitNOFILE='"${NODE_NOFILE_LIMIT}"'" \
        /etc/systemd/system/containerd.service.d/nofile.conf 2>/dev/null &&
      [ "$(systemctl show containerd -p LimitNOFILE --value 2>/dev/null)" = "'"${NODE_NOFILE_LIMIT}"'" ]
    ' 2>/dev/null; then
      log "  ${node}: containerd RLIMIT_NOFILE already capped to ${NODE_NOFILE_LIMIT} — skipping restart."
      continue
    fi
    if docker exec "${node}" sh -c '
      set -e
      mkdir -p /etc/systemd/system/containerd.service.d
      printf "[Service]\nLimitNOFILE='"${NODE_NOFILE_LIMIT}"'\n" \
        > /etc/systemd/system/containerd.service.d/nofile.conf
      systemctl daemon-reload
      systemctl restart containerd
    ' >/dev/null 2>&1; then
      log "  ${node}: containerd RLIMIT_NOFILE set to ${NODE_NOFILE_LIMIT}."
      restarted=true
    else
      log "  WARNING: failed to cap RLIMIT_NOFILE on ${node} — uWSGI workloads (Keystone) may OOM-crashloop."
    fi
  done

  # containerd was just restarted on at least one node; give the node(s) a moment
  # to re-register with the API server before Step 2 starts issuing kubectl apply
  # against them. Skipped when no containerd was restarted (every node's drop-in
  # already matched), so a healthy same-parameter re-run stays read-only here.
  if [[ "${restarted}" == "true" ]]; then
    wait_for_node_ready "${POD_TIMEOUT}"
  fi
}

# ---------------------------------------------------------------------------
# wait_for_node_ready — Wait until every kind node reports Ready=True.
#
# Called after cap_node_nofile restarts containerd, so the subsequent kubectl
# apply steps do not race a briefly-NotReady kubelet. Polls every 5s up to the
# supplied timeout; on timeout it logs the node status and returns 0 anyway. The
# wait is best-effort — like cap_node_nofile itself, it must never abort the
# deploy, so callers do not check its status.
# ---------------------------------------------------------------------------
wait_for_node_ready() {
  local timeout="$1"
  local deadline=$(( $(date +%s) + timeout ))

  log "Waiting up to ${timeout}s for all nodes to be Ready..."

  while true; do
    local not_ready
    not_ready=$(kubectl get nodes -o json 2>/dev/null \
      | jq -r '[.items[] | select((.status.conditions[]? | select(.type == "Ready") | .status) != "True")] | length' 2>/dev/null) || true

    if [[ "${not_ready}" == "0" ]]; then
      log "All nodes are Ready."
      return 0
    fi

    if [[ $(date +%s) -ge ${deadline} ]]; then
      log "WARNING: not all nodes Ready after ${timeout}s; continuing anyway."
      kubectl get nodes 2>/dev/null || true
      return 0
    fi

    sleep 5
  done
}

# ---------------------------------------------------------------------------
# start_registry_cache — Bring up one distribution-registry pull-through proxy
# per upstream on the kind Docker network, each backed by a persistent named
# volume.
#
# The registry runs in proxy mode via one env var
# (REGISTRY_PROXY_REMOTEURL=<upstream>); its default config already serves on
# :5000 with filesystem storage at /var/lib/registry, so no config file is
# rendered or mounted. A second one, REGISTRY_STORAGE_DELETE_ENABLED=true, lets
# the proxy remove what it expires: registry 2.8.3 drops a blob 7 days after it
# fetched it by deleting it from its own storage, and without the option that
# delete returns ErrUnsupported, the scheduler logs the error and the blob stays
# on the volume for good. Clients still cannot delete: in proxy mode the
# registry answers every DELETE with `unsupported`. A proxy started without the
# option keeps running without it; PURGE_REGISTRY_CACHE=true make
# teardown-infra removes it. On a cache miss the proxy streams the blob from the
# upstream to containerd while writing it to the volume, so even a cold pull runs
# at ~origin speed. containerd sends the proxy the BARE repository path (no
# registry host); because each proxy fronts exactly one upstream the mapping is
# unambiguous — `library/nginx` cannot be confused with `c5c3/keystone`.
#
# Idempotent and reused across cluster recreates: a proxy that is already running
# is left untouched (only re-attached to the network if needed); a stale/exited
# one is removed and recreated. The containers and volumes carry the
# `cobaltcore.registry-cache=true` label so teardown-infra.sh's PURGE_REGISTRY_CACHE
# path can find and remove them without knowing the upstream set. Names are NOT
# scoped by CLUSTER_NAME so a single warm cache serves every kind cluster.
#
# Best-effort: a failure to start any single proxy logs a warning and continues —
# the mirror entries advertise capabilities ["pull","resolve"], so containerd
# falls back to the origin and the deploy still succeeds (just uncached).
#
# No-op unless WITH_REGISTRY_CACHE=true (the caller gates it, but guard here too
# so the function is safe to call directly).
# ---------------------------------------------------------------------------
start_registry_cache() {
  if [[ "${WITH_REGISTRY_CACHE}" != "true" ]]; then
    return 0
  fi

  # The `kind` network is created by `kind create cluster`; this runs after
  # Step 1, so it should exist. If it does not, the proxy containers would be
  # unreachable from the nodes — warn and skip rather than abort the deploy.
  if ! docker network inspect "${KIND_DOCKER_NETWORK}" >/dev/null 2>&1; then
    log "WARNING: Docker network '${KIND_DOCKER_NETWORK}' not found — skipping registry cache (kind nodes could not reach it)."
    return 0
  fi

  log "Starting registry pull-through caches (image ${REGISTRY_CACHE_IMAGE}) on network '${KIND_DOCKER_NETWORK}'..."

  local entry host url suffix container volume
  for entry in "${REGISTRY_CACHE_UPSTREAMS[@]}"; do
    IFS='|' read -r host url suffix <<<"${entry}"
    container="registry-cache-${suffix}"
    volume="registry-cache-${suffix}-data"

    # Persistent storage volume (survives kind delete / recreate).
    if ! docker volume inspect "${volume}" >/dev/null 2>&1; then
      docker volume create --label cobaltcore.registry-cache=true "${volume}" >/dev/null 2>&1 \
        || log "  WARNING: failed to create volume ${volume}."
    fi

    # Already running → ensure it is on the kind network and move on. This is
    # the common reuse-across-recreate path.
    if [[ "$(docker inspect -f '{{.State.Running}}' "${container}" 2>/dev/null)" == "true" ]]; then
      docker network connect "${KIND_DOCKER_NETWORK}" "${container}" >/dev/null 2>&1 || true
      log "  ${container}: already running (${host} → ${url}), $(registry_cache_size "${container}")."
      continue
    fi

    # Exists but stopped/exited → remove so we can recreate cleanly.
    docker rm -f "${container}" >/dev/null 2>&1 || true

    if docker run -d \
      --name "${container}" \
      --restart unless-stopped \
      --label cobaltcore.registry-cache=true \
      --network "${KIND_DOCKER_NETWORK}" \
      -e "REGISTRY_PROXY_REMOTEURL=${url}" \
      -e "REGISTRY_STORAGE_DELETE_ENABLED=true" \
      -v "${volume}:/var/lib/registry" \
      "${REGISTRY_CACHE_IMAGE}" >/dev/null 2>&1; then
      log "  ${container}: started (${host} → ${url}), $(registry_cache_size "${container}")."
    else
      log "  WARNING: failed to start ${container} for ${host}; containerd will fall back to the origin."
    fi
  done
}

# ---------------------------------------------------------------------------
# registry_cache_size CONTAINER — Echo how much the proxy's volume holds, as
# `<size> cached` from `du -sh /var/lib/registry` inside the container, or
# `size unknown` when the exec fails or prints nothing. start_registry_cache
# appends it to each proxy's log line, so a job log tells a warm runner from a
# cold one. Never fails the deploy.
# ---------------------------------------------------------------------------
registry_cache_size() {
  local out size=""
  out="$(docker exec "$1" du -sh /var/lib/registry 2>/dev/null)" || out=""
  read -r size _ <<<"${out}"
  if [[ -n "${size}" ]]; then
    echo "${size} cached"
  else
    echo "size unknown"
  fi
}

# ---------------------------------------------------------------------------
# wire_node_registry_mirror — Point every kind node's containerd at the registry
# caches by writing a hosts.toml per upstream under /etc/containerd/certs.d/.
#
# Same docker-exec mechanism as cap_node_nofile. The kind config already set
# `config_path = /etc/containerd/certs.d` (render_kind_config), so containerd
# picks these up per pull with no restart. Each file names the upstream `server`
# fallback and a single mirror `[host."http://<proxy>:5000"]` with capabilities
# ["pull","resolve"]; if the mirror is unreachable containerd falls straight
# through to `server`, so a down cache never hard-breaks a pull.
#
# Best-effort per node/host: a docker-exec failure warns but does not abort the
# deploy. No-op unless WITH_REGISTRY_CACHE=true.
#
# containerd only honours these files when it was started with the certs.d
# config_path, which render_kind_config injects only on a fresh `kind create
# cluster` under WITH_REGISTRY_CACHE=true. When the probe finds a node whose
# containerd config lacks that setting (the cluster was created without the
# flag), we warn that the mirror files are inert and name the recreate remedy —
# but still write them, so they become active if the cluster is later recreated
# with the flag.
# ---------------------------------------------------------------------------
wire_node_registry_mirror() {
  if [[ "${WITH_REGISTRY_CACHE}" != "true" ]]; then
    return 0
  fi

  local nodes
  nodes=$(kind get nodes --name "${CLUSTER_NAME}" 2>/dev/null) || true
  if [[ -z "${nodes}" ]]; then
    log "WARNING: no kind nodes found for cluster '${CLUSTER_NAME}' — skipping registry-mirror wiring."
    return 0
  fi

  log "Wiring containerd registry mirrors on kind node(s): ${nodes//$'\n'/ }"

  local node entry host url suffix container
  for node in ${nodes}; do
    if ! docker exec "${node}" grep -q '/etc/containerd/certs.d' /etc/containerd/config.toml 2>/dev/null; then
      log "  WARNING: ${node}: containerd config lacks the 'config_path = /etc/containerd/certs.d'"
      log "           registry setting — cluster '${CLUSTER_NAME}' was created WITHOUT"
      log "           WITH_REGISTRY_CACHE=true. The hosts.toml mirror files written below will"
      log "           be IGNORED and image pulls fall back to the origin registries. To activate"
      log "           the cache, recreate the cluster with WITH_REGISTRY_CACHE=true (e.g."
      log "           \`make teardown-infra && WITH_REGISTRY_CACHE=true make deploy-infra\`)."
    fi
    for entry in "${REGISTRY_CACHE_UPSTREAMS[@]}"; do
      IFS='|' read -r host url suffix <<<"${entry}"
      container="registry-cache-${suffix}"
      # HOSTS_HOST/HOSTS_SERVER/HOSTS_MIRROR are passed through `docker exec env`
      # so the values are not interpolated by the node shell — only written into
      # the heredoc verbatim.
      if docker exec \
        -e HOSTS_HOST="${host}" \
        -e HOSTS_SERVER="${url}" \
        -e HOSTS_MIRROR="http://${container}:5000" \
        "${node}" sh -c '
          set -e
          dir="/etc/containerd/certs.d/${HOSTS_HOST}"
          mkdir -p "${dir}"
          cat > "${dir}/hosts.toml" <<EOF
server = "${HOSTS_SERVER}"

[host."${HOSTS_MIRROR}"]
  capabilities = ["pull", "resolve"]
EOF
        ' >/dev/null 2>&1; then
        log "  ${node}: ${host} → ${container}."
      else
        log "  WARNING: failed to write ${host} mirror on ${node}; that registry will pull from the origin."
      fi
    done
  done
}

# ---------------------------------------------------------------------------
# main — Orchestrate the 8-step deployment sequence.
# ---------------------------------------------------------------------------
main() {
  log "=========================================="
  log "  Deploy Infrastructure to Kind Cluster"
  log "=========================================="
  log "Cluster name        : ${CLUSTER_NAME}"
  log "HelmRelease timeout : ${HELMRELEASE_TIMEOUT}s"
  log "Pod timeout         : ${POD_TIMEOUT}s"
  log "ExternalSecret timeout : ${EXTERNALSECRET_TIMEOUT}s"
  log "Webhook timeout     : ${WEBHOOK_TIMEOUT}s"
  if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
    if [[ "${EXTERNAL_LOADBALANCER}" == "true" ]]; then
      log "Cluster mode        : external (EXTERNAL_CLUSTER=true; overlay ${OVERLAY_ROOT}; Gateway on a load-balancer address, port ${PUBLIC_PORT}, sources: ${PUBLIC_SOURCE_RANGES:-any})"
    else
      log "Cluster mode        : external (EXTERNAL_CLUSTER=true; overlay ${OVERLAY_ROOT}; Gateway through a port-forward on local port ${PUBLIC_PORT}, EXTERNAL_LOADBALANCER=${EXTERNAL_LOADBALANCER})"
    fi
  else
    log "Cluster mode        : kind (set EXTERNAL_CLUSTER=true to deploy onto the current kubeconfig context)"
    log "Kind host port      : ${KIND_HOST_PORT} → 31443 (override via KIND_HOST_PORT)"
  fi
  log "Kind config         : ${KIND_CONFIG} (override via KIND_CONFIG)"
  log "Node RLIMIT_NOFILE  : ${NODE_NOFILE_LIMIT:-<unset — skip cap>} (override via NODE_NOFILE_LIMIT)"
  log "Chaos Mesh         : ${WITH_CHAOS_MESH} (set WITH_CHAOS_MESH=true to install)"
  log "OVN kernel modules  : ${WITH_OVN_KERNEL_MODULES} (set WITH_OVN_KERNEL_MODULES=true to modprobe openvswitch and geneve on the host)"
  log "Prometheus stack    : ${WITH_PROMETHEUS} (set WITH_PROMETHEUS=true to install)"
  log "metrics-server      : ${WITH_METRICS_SERVER} (set WITH_METRICS_SERVER=true to install)"
  log "VPA recommender    : ${WITH_VPA} (set WITH_VPA=true to install the recommender and metrics-server)"
  log "frr-k8s             : ${WITH_FRR_K8S} (set WITH_FRR_K8S=true to install)"
  log "dizzy stack         : ${WITH_DIZZY} (VictoriaMetrics + Grafana for dizzy load/chaos runs; set WITH_DIZZY=true to install)"
  log "NFS storage stack   : ${WITH_NFS} (set WITH_NFS=true for the NFS server + csi-driver-nfs; in kind mode it also modprobes nfs/nfsv4 on the host, under EXTERNAL_CLUSTER=true the pods of the overlay's nfs/ load them on the nodes)"
  log "Ceph storage stack  : ${WITH_CEPH} (set WITH_CEPH=true for the Rook operator and a Ceph on raw block volumes; external cluster only)"
  log "Message bus         : ${WITH_MESSAGING} (set WITH_MESSAGING=true for the development shared-rabbitmq broker)"
  log "Registry cache      : ${WITH_REGISTRY_CACHE} (set WITH_REGISTRY_CACHE=true for a pull-through cache on this host)"
  log "ControlPlane stack  : ${WITH_CONTROLPLANE} (set WITH_CONTROLPLANE=true to provision infra via the c5c3 ControlPlane)"
  log "Infrastructure only : ${INFRA_ONLY} (set INFRA_ONLY=true for a target cluster that runs no CobaltCore OpenStack operator)"
  if [[ "${WITH_CONTROLPLANE}" == "true" ]]; then
    log "ControlPlane operators : ${CONTROLPLANE_OPERATORS} (flux = published chart + K-ORC Flux source; external = operators deployed out of band)"
    log "ControlPlane backing   : MariaDB replicas=${CONTROLPLANE_DB_REPLICAS:-<profile>} (>1 = Galera) storage=${CONTROLPLANE_DB_STORAGE:-<profile>}, Memcached replicas=${CONTROLPLANE_CACHE_REPLICAS:-<profile>} (unset = the CR's sizing profile; pin via CONTROLPLANE_DB_REPLICAS / CONTROLPLANE_DB_STORAGE / CONTROLPLANE_CACHE_REPLICAS)"
  fi
  log ""

  # Pre-flight checks
  preflight_checks

  # Load chaos-mesh kernel modules on the host before creating the cluster.
  # Kind nodes share the host kernel; NetworkChaos needs ipset/tc modules.
  # Gated on WITH_CHAOS_MESH so the default Quick Start does not require
  # passwordless sudo or modprobe access. In external mode this machine is not
  # a node of the cluster; the DaemonSet of the overlay's chaos-mesh/ loads
  # the modules on the nodes instead.
  if [[ "${WITH_CHAOS_MESH}" == "true" ]]; then
    if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
      log "Skipping the host-side chaos-mesh kernel modules (EXTERNAL_CLUSTER=true; DaemonSet chaos-mesh-modules of ${OVERLAY_ROOT}/chaos-mesh loads them on the nodes)."
    else
      load_chaos_mesh_kernel_modules
    fi
  else
    log "Skipping chaos-mesh kernel modules (WITH_CHAOS_MESH=false)."
  fi

  # Load the OVN chassis modules the same way, gated on
  # WITH_OVN_KERNEL_MODULES so the default Quick Start does not require
  # passwordless sudo or modprobe access.
  if [[ "${WITH_OVN_KERNEL_MODULES}" == "true" ]]; then
    load_ovn_kernel_modules
  else
    log "Skipping OVN kernel modules (WITH_OVN_KERNEL_MODULES=false)."
  fi

  # Load the NFS client modules the same way, gated on WITH_NFS so the default
  # Quick Start needs neither sudo nor modprobe access. In external mode this
  # machine is not a node of the cluster; the pods of the overlay's nfs/ load
  # the modules on the nodes instead.
  if [[ "${WITH_NFS}" == "true" ]]; then
    if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
      log "Skipping the host-side NFS kernel modules (EXTERNAL_CLUSTER=true; the pods of ${OVERLAY_ROOT}/nfs load them on the nodes)."
    else
      load_nfs_kernel_modules
    fi
  else
    log "Skipping NFS kernel modules (WITH_NFS=false)."
  fi

  # Step 1: Create kind cluster. The external-cluster mode creates none and checks
  # the current context's cluster instead; SKIP_KIND_CREATE has no effect there.
  if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
    log "=== Step 1/8: External cluster (EXTERNAL_CLUSTER=true): no cluster is created ==="
    warn_unused_kind_config "the cluster is external (EXTERNAL_CLUSTER=true)"
    check_external_cluster
  elif [[ "${SKIP_KIND_CREATE:-false}" == "true" ]]; then
    log "=== Step 1/8: Create kind cluster ==="
    warn_unused_kind_config "the cluster is pre-created (SKIP_KIND_CREATE=true)"
    log "SKIP_KIND_CREATE=true — assuming kind cluster '${CLUSTER_NAME}' already exists (CI mode)."
  elif kind get clusters 2>/dev/null | grep -x "${CLUSTER_NAME}" >/dev/null; then
    log "=== Step 1/8: Create kind cluster ==="
    warn_unused_kind_config "kind cluster '${CLUSTER_NAME}' already exists"
    log "Kind cluster '${CLUSTER_NAME}' already exists — skipping creation."
  else
    log "=== Step 1/8: Create kind cluster ==="
    # Render the KIND_CONFIG file (default hack/kind-config.yaml) into a
    # tempfile so KIND_HOST_PORT overrides take effect without mutating the
    # checked-in file. We do not install a cleanup trap here:
    # openbao_bootstrap registers its own EXIT trap later in the run and a
    # second `trap ... EXIT` would overwrite it, leaking BAO_TOKEN into the
    # environment. The tempfile is a few hundred bytes and `/tmp` is
    # volume-cleared at reboot, so explicit deletion post-success is
    # sufficient.
    local kind_cfg
    kind_cfg="$(mktemp -t cobaltcore-kind-config.XXXXXX.yaml)"
    render_kind_config "${kind_cfg}"
    kind create cluster \
      --name "${CLUSTER_NAME}" \
      --config "${kind_cfg}" \
      --wait 60s
    rm -f "${kind_cfg}"
    log "Kind cluster '${CLUSTER_NAME}' created."
  fi

  # Cap containerd's RLIMIT_NOFILE on every node before any workload lands.
  # Runs on all three kind Step-1 paths (fresh create, pre-existing cluster,
  # SKIP_KIND_CREATE) because the fd limit is a property of the node's
  # containerd, not of how the cluster came to exist, and a uWSGI workload
  # (Keystone) scheduled later would otherwise OOM-crashloop. See #546. The
  # external cluster's nodes are not kind nodes this script can exec into.
  if [[ "${EXTERNAL_CLUSTER}" != "true" ]]; then
    cap_node_nofile
  else
    log "Skipping the containerd RLIMIT_NOFILE cap (EXTERNAL_CLUSTER=true; the nodes are not kind nodes)."
  fi

  # Reject a cluster deployed before the shared-services relocation. Runs here
  # because it needs a reachable cluster (so not in preflight_checks) but must
  # precede the first manifest apply in Step 2.
  check_relocated_infrastructure

  # Opt-in transparent registry pull-through cache (#564). Bring up the registry
  # proxies (now that the `kind` network exists) and wire every node's containerd
  # at them, before any image is pulled. Both are best-effort and no-op unless
  # WITH_REGISTRY_CACHE=true; the containerd config_path patch they rely on is
  # injected only into the rendered kind config (render_kind_config), so it takes
  # effect on a freshly created cluster. Both steps run BEFORE Step 2 so the very
  # first flux-operator / chart image pull can already hit the cache.
  if [[ "${WITH_REGISTRY_CACHE}" == "true" ]]; then
    start_registry_cache
    wire_node_registry_mirror
  else
    log "Skipping registry pull-through cache (WITH_REGISTRY_CACHE=false)."
  fi

  # Step 2: Install flux-operator and apply FluxInstance (/)
  #
  # Only the two bootstrap-scope manifests are applied here — the Namespace
  # resources and the FluxInstance CR. HelmRepository/HelmRelease objects from
  # deploy/bases/operators/{sources,releases}/ intentionally come later (Step 3):
  # flux-operator's install.yaml only registers the fluxcd.controlplane.io
  # CRDs, and the source.toolkit.fluxcd.io / helm.toolkit.fluxcd.io CRDs
  # consumed by those objects are materialised only after the flux-operator
  # reconciles this FluxInstance. Applying them before wait_for_fluxinstance
  # would abort the script under `set -euo pipefail` with 'no matches for kind
  # "HelmRepository" in version "source.toolkit.fluxcd.io/v1"'.
  log "=== Step 2/8: Install flux-operator + apply FluxInstance ==="
  kubectl apply -f \
    "https://github.com/controlplaneio-fluxcd/flux-operator/releases/download/${FLUX_OPERATOR_VERSION}/install.yaml"
  kubectl apply -f "${REPO_ROOT}/deploy/bases/operators/namespaces.yaml"
  kubectl apply -f "${REPO_ROOT}/deploy/bases/flux/fluxinstance.yaml"
  wait_for_fluxinstance "${HELMRELEASE_TIMEOUT}"
  log "flux-operator installed and FluxInstance/flux is Ready."

  install_gateway_api_crds
  install_envoy_gateway_crds

  # Step 3: Apply base kustomize overlay (namespaces, HelmRepos, HelmReleases)
  #
  # Safe to run only after Step 2's wait_for_fluxinstance succeeds — at that
  # point flux-operator has materialised the Flux toolkit CRDs (source/helm
  # /kustomize/notification), so HelmRepository and HelmRelease objects under
  # deploy/bases/operators/{sources,releases}/ resolve to known Kinds.
  log "=== Step 3/8: Apply base kustomize overlay ==="
  kubectl apply -k "${OVERLAY_ROOT}/base"
  log "Base kustomize overlay applied."

  # Opt-in chaos-mesh overlay. Layered on top of the base so the
  # default Quick Start stays minimal; enable with WITH_CHAOS_MESH=true.
  # Both environment overlays import deploy/bases/chaos-mesh as a directory.
  # kubectl's embedded kustomize renders both under the default
  # LoadRestrictionsRootOnly security check — no `--load-restrictor` flag
  # required (kubectl's embedded kustomize does not expose one,
  # kubernetes/kubectl#948).
  #
  # In external mode the DaemonSet chaos-mesh-modules loads the NetworkChaos
  # modules on every node; a node that cannot load one keeps its pod in Init,
  # and the rollout wait fails the run before Phase 3 waits for the release.
  if [[ "${WITH_CHAOS_MESH}" == "true" ]]; then
    kubectl apply -k "${OVERLAY_ROOT}/chaos-mesh"
    log "Chaos Mesh overlay ${OVERLAY_ROOT}/chaos-mesh applied (WITH_CHAOS_MESH=true)."
    if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
      if ! kubectl rollout status daemonset/chaos-mesh-modules -n chaos-mesh --timeout="${POD_TIMEOUT}s"; then
        log "ERROR: DaemonSet chaos-mesh/chaos-mesh-modules did not roll out, so not every node has the NetworkChaos kernel modules. Read 'kubectl logs -n chaos-mesh -l app.kubernetes.io/name=chaos-mesh-modules -c load --prefix --tail=-1'."
        exit 1
      fi
      log "Chaos Mesh kernel modules loaded on every node."
    fi
  fi

  # Opt-in kube-prometheus-stack overlay. Layered on top of
  # the base so the default Quick Start stays minimal; enable with
  # WITH_PROMETHEUS=true. Kind uses prometheus-managed, leaving the monitoring
  # Namespace owned by the base. External mode preserves the overlay's
  # prometheus/ entry point; the built-in lab also uses the managed composition.
  # kubectl's embedded kustomize renders both under the default
  # LoadRestrictionsRootOnly security check — same contract as the chaos-mesh
  # overlay (no `--load-restrictor` flag required, kubernetes/kubectl#948).
  #
  # The dashboard JSON copy step stages the Grafana
  # dashboard from operators/keystone/dashboards/ into deploy/bases/prometheus/
  # so configMapGenerator can reference it without a parent-dir traversal; the
  # lab overlay reads the same file through its resource. The
  # single source of truth lives at operators/keystone/dashboards/; the
  # destination is git-ignored as a build artifact, and the copy is idempotent
  # so `git status` after `make deploy-infra` shows no unexpected modifications.
  # The copy MUST run immediately before `kubectl apply -k` so the file exists
  # when kustomize renders the ConfigMap.
  if [[ "${WITH_PROMETHEUS}" == "true" ]]; then
    cp -f "${REPO_ROOT}/operators/keystone/dashboards/keystone-operator.json" "${REPO_ROOT}/deploy/bases/prometheus/keystone-operator.json"
    log "Dashboard JSON copied into deploy/bases/prometheus/ for kustomize configMapGenerator (WITH_PROMETHEUS=true)."
    kubectl apply -k "${PROMETHEUS_OVERLAY_ROOT}"
    log "Prometheus overlay ${PROMETHEUS_OVERLAY_ROOT} applied (WITH_PROMETHEUS=true)."
  fi

  # Opt-in metrics-server overlay. Layered on top of the base so the default
  # Quick Start stays minimal; enable with WITH_METRICS_SERVER=true. The
  # overlay is self-contained (no `../../` parent-dir references), so kubectl's
  # embedded kustomize renders it under the default LoadRestrictionsRootOnly
  # security check — same contract as the chaos-mesh and prometheus overlays
  # (no `--load-restrictor` flag required, kubernetes/kubectl#948). It installs
  # the resource-metrics API the autoscaling recipe's HPA depends on.
  if [[ "${WITH_METRICS_SERVER}" == "true" ]]; then
    kubectl apply -k "${REPO_ROOT}/deploy/overlays/kind/metrics-server"
    log "metrics-server kind overlay applied (WITH_METRICS_SERVER=true)."
  fi

  # Opt-in VPA recommender overlay for the sizing measurement, applied right
  # after metrics-server, whose resource-metrics API the recommender reads.
  # Self-contained like the overlays above, so no `--load-restrictor` flag.
  if [[ "${WITH_VPA}" == "true" ]]; then
    kubectl apply -k "${REPO_ROOT}/deploy/overlays/kind/vpa"
    log "VPA recommender kind overlay applied (WITH_VPA=true)."
  fi

  # Opt-in frr-k8s overlay for the BGP fabric suite. Self-contained like the
  # overlays above, so no `--load-restrictor` flag. The DaemonSet starts on
  # no node until one carries openstack.c5c3.io/frr-k8s=true.
  if [[ "${WITH_FRR_K8S}" == "true" ]]; then
    kubectl apply -k "${REPO_ROOT}/deploy/overlays/kind/frr-k8s"
    log "frr-k8s kind overlay applied (WITH_FRR_K8S=true)."
  fi

  # Opt-in dizzy overlay (VictoriaMetrics + Grafana). Layered on top of the base
  # so the default Quick Start stays minimal; enable with WITH_DIZZY=true. The
  # environment overlays import deploy/bases/dizzy as a directory. Kubectl's
  # embedded kustomize renders both under the default LoadRestrictionsRootOnly
  # check — same contract as the chaos-mesh, prometheus, and metrics-server
  # overlays (no `--load-restrictor` flag required, kubernetes/kubectl#948).
  if [[ "${WITH_DIZZY}" == "true" ]]; then
    # Stage the three Grafana dashboard JSONs from the pinned dizzy release into
    # the git-ignored deploy/bases/dizzy/dashboards/ so the overlay's
    # configMapGenerator can reference them without a parent-dir traversal (same
    # LoadRestrictionsRootOnly contract as the prometheus overlay's staged JSON).
    # This MUST run immediately before `kubectl apply -k` so the files exist when
    # kustomize renders the ConfigMap. The lab overlay reads the same directory.
    "${SCRIPT_DIR}/dizzy.sh" stage-dashboards
    kubectl apply -k "${OVERLAY_ROOT}/dizzy"
    log "dizzy overlay ${OVERLAY_ROOT}/dizzy applied (WITH_DIZZY=true)."
    # VictoriaMetrics OTLP ingest is exposed on host 8428 → NodePort 30428 via
    # the kind extraPortMapping in hack/kind-config.yaml. A cluster created
    # before that mapping was added lacks the port, so host→VictoriaMetrics OTLP
    # ingest will not work. Probe the control-plane node's published port and
    # warn (but continue) so the operator knows to recreate the cluster. The
    # external mode has no kind node; its ingest is a port-forward.
    if [[ "${EXTERNAL_CLUSTER}" != "true" ]]; then
      local dizzy_metrics_port
      dizzy_metrics_port="$(docker port "${CLUSTER_NAME}-control-plane" 30428/tcp 2>/dev/null || true)"
      if [[ -z "${dizzy_metrics_port}" ]]; then
        log "  WARNING: cluster '${CLUSTER_NAME}' predates the dizzy metrics port mapping"
        log "           (host 8428 → NodePort 30428) in hack/kind-config.yaml. Host→"
        log "           VictoriaMetrics OTLP ingest will NOT work. To activate it, recreate"
        log "           the cluster with WITH_DIZZY=true (e.g."
        log "           \`make teardown-infra && WITH_DIZZY=true make deploy-infra\`)."
      fi
    fi
  fi

  # Opt-in NFS overlay: the in-cluster NFS server plus the csi-driver-nfs
  # mounter. Layered on top of the base so the default Quick Start stays
  # minimal; enable with WITH_NFS=true. Both environment overlays import
  # deploy/bases/nfs as a directory and keep their storage/node settings local.
  # Kubectl's embedded kustomize renders both under the default
  # LoadRestrictionsRootOnly security check (no `--load-restrictor` flag
  # required, kubernetes/kubectl#948), same contract as the chaos-mesh,
  # prometheus, metrics-server and dizzy overlays.
  #
  # The rollout waits are hard gates. Asking for WITH_NFS=true and getting a
  # server whose prepare-exports or Ganesha exits is an error, not a warning.
  # In external mode the DaemonSet nfs-client-modules loads nfs and nfsv4 on
  # every node; a node that cannot load them keeps its pod in Init, and the
  # wait on it fails the run.
  if [[ "${WITH_NFS}" == "true" ]]; then
    # `CSIDriver.spec.volumeLifecycleModes` is immutable, so a cluster whose
    # nfs.csi.k8s.io predates `feature.enableInlineVolume` cannot be upgraded
    # in place: the API server rejects the chart's patch, the csi-driver-nfs
    # HelmRelease burns its remediation retries, and Step 4's wait below runs
    # into its timeout with the cause buried in the HelmRelease status. Every
    # reused cluster is in that state — a second `WITH_NFS=true make
    # deploy-infra`, or a self-hosted runner keeping a warm cluster across jobs
    # (SKIP_KIND_CREATE=true). Drop the object BEFORE the overlay apply, so the
    # helm-controller never attempts the rejected upgrade, and let the chart
    # recreate it with both lifecycle modes. The object holds no data and no
    # workload references it; the chart registers it again, and the block
    # after the apply below is what makes sure that actually happened.
    #
    # Only a definite "not found" counts as absence. Every other kubectl failure
    # (an API server still settling after `kind create cluster`, an RBAC denial
    # on the cluster-scoped read, a TLS handshake timeout on a loaded runner)
    # aborts: an unreadable cluster is not one without a CSIDriver, and silently
    # reading it as one walks into the rejected upgrade this guard exists to
    # prevent. Same posture as relocated_object_exists above. A NotFound itself
    # is two different clusters — the fresh one, which needs nothing, and one an
    # earlier run left driverless — told apart by the HelmRelease below.
    local nfs_lifecycle_modes nfs_probe_rc=0 nfs_csidriver_absent=false
    nfs_lifecycle_modes="$(kubectl get csidriver nfs.csi.k8s.io \
      -o 'jsonpath={.spec.volumeLifecycleModes}' 2>&1)" || nfs_probe_rc=$?
    if [[ "${nfs_probe_rc}" -eq 0 ]]; then
      if [[ "${nfs_lifecycle_modes}" != *Ephemeral* ]]; then
        log "CSIDriver/nfs.csi.k8s.io predates the Ephemeral lifecycle mode (modes: ${nfs_lifecycle_modes:-<none>}); deleting it so the chart recreates it (the field is immutable)."
        # --ignore-not-found because the read above and this delete are two
        # calls: a helm-controller remediation rollback can drop the object in
        # between, and a bare NotFound would abort the whole run under `set -e`
        # mid-Step-3 over an object that already reached the wanted state.
        kubectl delete csidriver nfs.csi.k8s.io --ignore-not-found
        nfs_csidriver_absent=true
      fi
    elif ! grep -qi "not found" <<<"${nfs_lifecycle_modes}"; then
      log "ERROR: cannot read CSIDriver/nfs.csi.k8s.io to check its lifecycle modes:"
      log "         ${nfs_lifecycle_modes}"
      log "       Refusing to continue: an unreadable cluster is not one without the"
      log "       driver, and skipping the check leaves the csi-driver-nfs upgrade to"
      log "       fail on the immutable field. Restore access and rerun."
      exit 1
    elif kubectl get helmrelease csi-driver-nfs -n kube-system &>/dev/null; then
      # A definite NotFound on a cluster that ALREADY carries the release: an
      # earlier run deleted the object above and then died before the forced
      # reconcile below put it back (a failed apply under `set -e`, a cancelled
      # job, a runner that went away — all documented on this pool). Nothing
      # recovers from that on its own: the overlay apply below is byte-identical
      # to the live HelmRelease so no generation is bumped, `spec.driftDetection`
      # is unset, and helm-controller does not retry the upgrade it already
      # exhausted on the immutable field. Without this branch the NotFound would
      # take the skip path on every later run and the cluster would stay
      # driverless forever. A fresh cluster has no such HelmRelease yet and is
      # untouched.
      log "CSIDriver/nfs.csi.k8s.io is absent while the csi-driver-nfs HelmRelease exists; an earlier run dropped it without getting it back. Forcing the release to recreate it."
      nfs_csidriver_absent=true
    fi
    # The policy goes first, so the server never listens without it.
    if [[ "${EXTERNAL_CLUSTER}" == "true" && -f "${OVERLAY_ROOT}/nfs/client-policy.yaml" ]]; then
      apply_nfs_client_policy
    fi
    kubectl apply -k "${OVERLAY_ROOT}/nfs"
    log "NFS overlay ${OVERLAY_ROOT}/nfs applied (WITH_NFS=true)."
    if [[ "${nfs_csidriver_absent}" == "true" ]]; then
      # The apply above is a no-op on the cluster that needs it most: one that
      # already ran this overlay, had its upgrade rejected on the immutable
      # field and burned all three `upgrade.remediation.retries`. Its live
      # HelmRelease already equals what the overlay renders, so nothing bumps
      # the generation, `spec.driftDetection` is unset, and helm-controller does
      # not retry an exhausted upgrade on its interval — the object just dropped
      # would never come back on its own. Re-run the release with its failure
      # counts cleared: the annotation triple behind `flux reconcile helmrelease
      # --force --reset`, where forceAt and resetAt only take effect carrying
      # the requestedAt value. This is also the path the NotFound branch above
      # takes for a cluster an aborted earlier run left driverless.
      local nfs_reconcile_at
      nfs_reconcile_at="$(date +%s%N)"
      kubectl annotate helmrelease/csi-driver-nfs -n kube-system --overwrite \
        "reconcile.fluxcd.io/requestedAt=${nfs_reconcile_at}" \
        "reconcile.fluxcd.io/forceAt=${nfs_reconcile_at}" \
        "reconcile.fluxcd.io/resetAt=${nfs_reconcile_at}"
      # Gate on the object, not on the release: Phase 3's wait_for_helmreleases
      # only polls Ready=True on csi-driver-nfs, which a release helm considers
      # already deployed reports without the deleted CSIDriver ever returning. A
      # cluster with no NFS CSI driver at all is worse than the pre-Ephemeral one
      # this dropped, so say so here instead of later under the release's name.
      # The budget is HELMRELEASE_TIMEOUT and not POD_TIMEOUT because what has to
      # happen is a helm upgrade (or, on a cluster whose release never installed,
      # the install itself), not a pod start.
      log "Waiting for csi-driver-nfs to recreate CSIDriver/nfs.csi.k8s.io..."
      if ! kubectl wait --for=create csidriver/nfs.csi.k8s.io --timeout="${HELMRELEASE_TIMEOUT}s"; then
        log "ERROR: CSIDriver/nfs.csi.k8s.io is missing and csi-driver-nfs did not recreate it within ${HELMRELEASE_TIMEOUT}s; the cluster now has no NFS CSI driver. Inspect 'kubectl describe helmrelease csi-driver-nfs -n kube-system'."
        exit 1
      fi
      # `--for=create` returns the instant an object of that name exists and
      # says nothing about `spec.volumeLifecycleModes`, the one field this whole
      # guard is about. The cluster that gets here is by construction one whose
      # csi-driver-nfs release is remediating, and its `upgrade.remediation`
      # strategy is the default rollback: a rollback racing the delete above
      # re-applies the previous release manifest, whose CSIDriver is the
      # PRE-Ephemeral one. The forced upgrade then hits the immutable field
      # again and is rejected, so an existence-only gate logs a green line over
      # a driver that cannot serve the inline volumes the cinder-operator
      # mounts, and Step 4 times out under the release's name instead.
      nfs_lifecycle_modes="$(kubectl get csidriver nfs.csi.k8s.io \
        -o 'jsonpath={.spec.volumeLifecycleModes}' 2>&1)" || nfs_lifecycle_modes=""
      if [[ "${nfs_lifecycle_modes}" != *Ephemeral* ]]; then
        log "ERROR: CSIDriver/nfs.csi.k8s.io came back WITHOUT the Ephemeral lifecycle mode (modes: ${nfs_lifecycle_modes:-<none>}); a csi-driver-nfs rollback recreated the pre-Ephemeral object and the forced upgrade was rejected on the immutable field again. Inspect 'kubectl describe helmrelease csi-driver-nfs -n kube-system'."
        exit 1
      fi
      log "CSIDriver/nfs.csi.k8s.io recreated by csi-driver-nfs with the Ephemeral lifecycle mode."
    fi
    if ! kubectl rollout status deployment/nfs-server -n openstack --timeout="${POD_TIMEOUT}s"; then
      log "ERROR: the NFS server did not roll out. Read 'kubectl logs -n openstack deployment/nfs-server -c prepare-exports' and 'kubectl logs -n openstack deployment/nfs-server -c nfs-server'."
      exit 1
    fi
    log "NFS server rolled out."
    # The clients, csi-nfs-node and nova-compute, mount through the kernel of
    # whatever node they run on, so every node needs nfs and nfsv4.
    if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
      if ! kubectl rollout status daemonset/nfs-client-modules -n openstack --timeout="${POD_TIMEOUT}s"; then
        log "ERROR: DaemonSet openstack/nfs-client-modules did not roll out, so not every node has the nfs and nfsv4 modules. Read 'kubectl logs -n openstack -l app.kubernetes.io/name=nfs-client-modules -c load --prefix --tail=-1'."
        exit 1
      fi
      log "NFS client modules loaded on every node."
    fi
  fi

  # Opt-in lab Ceph, first half: the Rook operator overlay, the ceph/ of the
  # overlay root, external cluster only (preflight_checks refuses WITH_CEPH=true
  # in kind mode). Its chart installs the ceph.rook.io CRDs the second half,
  # ceph/cluster/, needs, so that one waits for Step 5. Every resource of the
  # overlay is local, so kubectl's embedded kustomize renders it under the
  # default LoadRestrictionsRootOnly security check, the same contract as the
  # overlays above (no `--load-restrictor` flag, kubernetes/kubectl#948).
  if [[ "${WITH_CEPH}" == "true" ]]; then
    kubectl apply -k "${OVERLAY_ROOT}/ceph"
    log "Ceph operator overlay ${OVERLAY_ROOT}/ceph applied (WITH_CEPH=true)."
  fi

  # the c5c3 ControlPlane stack (c5c3-operator + image and the K-ORC
  # GitRepository/Kustomization) is published and valid, so it would reconcile —
  # but running the full chain is opt-in. WITH_CONTROLPLANE=true deploys it; the
  # default leaves it suspended so the bring-up stays light and the keystone E2E
  # path is unchanged.
  if [[ "${WITH_CONTROLPLANE}" == "true" && "${CONTROLPLANE_OPERATORS}" == "flux" ]]; then
    # Deploy the full ControlPlane stack via Flux from the published c5c3-operator
    # chart and the K-ORC GitRepository/Kustomization. The kind base overlay
    # suspends the keystone-, horizon-, glance-, placement-, barbican-, ovn-,
    # neutron-, cinder- and nova-operator HelmReleases for the local-build E2E
    # path; un-suspend all nine here so the projected service CRs can
    # reconcile.
    # The base applies the c5c3-operator HelmRelease and the k-orc
    # Kustomization suspended as well (see
    # deploy/bases/devstack/base/kustomization.yaml), and the c5c3-charts and
    # k-orc sources active. The c5c3-operator stays suspended here: the
    # WITH_CONTROLPLANE step below waits for the k-orc Kustomization and only
    # then resumes the release, so the operator pod first starts with the
    # K-ORC CRDs in place. The Kustomization is lifted here, with the
    # operators, so that wait is short. Until #1568 it was lifted at the end
    # of this run, minutes after the c5c3-operator pod started; the kubelet
    # had backed the crash loop off to 160 s or 300 s, and the pod missed the
    # 120 s admission probe.
    log "WITH_CONTROLPLANE=true: deploying the c5c3 ControlPlane stack (keystone-operator, horizon-operator, glance-operator, placement-operator, barbican-operator, ovn-operator, neutron-operator, cinder-operator, nova-operator, k-orc, c5c3-operator)."
    kubectl patch helmrelease keystone-operator -n keystone-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch helmrelease horizon-operator -n horizon-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch helmrelease glance-operator -n glance-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch helmrelease placement-operator -n placement-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch helmrelease barbican-operator -n barbican-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch helmrelease ovn-operator -n ovn-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch helmrelease neutron-operator -n neutron-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch helmrelease cinder-operator -n cinder-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch helmrelease nova-operator -n nova-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    kubectl patch kustomization/k-orc -n flux-system \
      --type merge -p '{"spec":{"suspend":false}}' 2>/dev/null || true
    # Pin the GHCR :latest operator images to their current digest so a
    # feature merged since the last deploy actually rolls out (the tag is
    # mutable; the digest is resolved now and injected via the per-operator
    # image-digest ConfigMaps that the HelmReleases consume via valuesFrom).
    # Best-effort: on failure the releases fall back to tag-only resolution,
    # exactly the pre-digest behaviour.
    "${SCRIPT_DIR}/refresh-operator-image-digests.sh" \
      || log "WARNING: operator image digest refresh failed (best-effort); HelmReleases will resolve :latest by tag."
  elif [[ "${WITH_CONTROLPLANE}" == "true" ]]; then
    # CONTROLPLANE_OPERATORS=external: the service operators (keystone, horizon,
    # glance), K-ORC, and c5c3-operator are deployed out of band (e.g. the
    # e2e-controlplane CI job uses local dev images). Suspend the Flux
    # ControlPlane stack — the service-operator HelmReleases stay suspended so
    # they do not fight the dev images deployed via hack/ci-deploy-operator.sh —
    # and let the rest of this run only prepare the shared prerequisites (TLS,
    # OpenBao + per-CR seeding, ESO store).
    log "WITH_CONTROLPLANE=true: ControlPlane operator stack provided externally (dev images); suspending the Flux stack."
    kubectl patch helmrelease c5c3-operator -n c5c3-system \
      --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
    kubectl patch kustomization k-orc -n flux-system \
      --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
    kubectl patch helmrepository c5c3-charts -n flux-system \
      --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
    kubectl patch gitrepository k-orc -n flux-system \
      --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
  else
    # Suspend the stack (best-effort, not awaited — see helm_releases below) so it
    # does not add idle reconcile churn competing with external-secrets /
    # kube-prometheus-stack for the controllers.
    log "Suspending the ControlPlane stack (c5c3-operator, k-orc); set WITH_CONTROLPLANE=true to deploy it."
    kubectl patch helmrelease c5c3-operator -n c5c3-system \
      --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
    kubectl patch kustomization k-orc -n flux-system \
      --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
    kubectl patch helmrepository c5c3-charts -n flux-system \
      --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
    kubectl patch gitrepository k-orc -n flux-system \
      --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
  fi

  # INFRA_ONLY overrides whichever branch above ran: this cluster receives placed
  # children from a management cluster and must run no CobaltCore OpenStack operator of its own.
  #
  # Every operator, not just c5c3: the WITH_CONTROLPLANE=true / flux branch above
  # un-suspends the nine service operators the kind base overlay suspends, so
  # covering c5c3 alone would leave that combination with two controller sets
  # server-side-applying the same Deployments, ConfigMaps and credential Secrets.
  # Both commands tolerate absence — the HelmRelease may not be applied yet on a
  # fresh cluster, and the Deployment exists only where the chart already
  # installed once.
  if [[ "${INFRA_ONLY}" == "true" ]]; then
    log "INFRA_ONLY=true: suspending every CobaltCore OpenStack operator HelmRelease and scaling its Deployment to zero."
    for operator in c5c3:c5c3-system keystone:keystone-system horizon:horizon-system \
                    glance:glance-system placement:placement-system barbican:barbican-system \
                    ovn:ovn-system neutron:neutron-system cinder:cinder-system \
                    nova:nova-system; do
      kubectl patch helmrelease "${operator%%:*}-operator" -n "${operator##*:}" \
        --type merge -p '{"spec":{"suspend":true}}' 2>/dev/null || true
      kubectl scale deployment -n "${operator##*:}" "${operator%%:*}-operator" --replicas=0 2>/dev/null || true
    done
  fi

  # Force-reconcile the Flux chart sources (HelmRepository and OCIRepository)
  # so chart indexes and pinned artifacts are available before HelmReleases
  # attempt to resolve charts. Without this, the helm-controller may see
  # unindexed or unfetched sources and wait until the next reconcile interval
  # (up to 1h) before retrying.
  reconcile_helmrepository_sources

  # Step 4: Wait for HelmReleases to become Ready (two phases)
  log "=== Step 4/8: Wait for HelmReleases ==="

  # Phase 1: cert-manager must be Ready before we can create TLS resources.
  log "Phase 1: Waiting for cert-manager..."
  wait_for_helmreleases "${HELMRELEASE_TIMEOUT}" cert-manager
  # On an install, Ready includes the chart's startup API check, which
  # waits for the admission path the Phase 2 applies take. An upgrade runs
  # no hook, so the probe stays as the script's own gate and uses the
  # manifest Phase 2 applies first.
  wait_for_cert_manager_webhook "${REPO_ROOT}/deploy/bases/tls/cluster-issuer.yaml" "${WEBHOOK_TIMEOUT}"

  # Phase 2: Apply TLS prerequisites that OpenBao and MariaDB need to start.
  # The openbao-tls Certificate creates the Secret mounted by the OpenBao
  # StatefulSet. The db-ca-issuer manifest creates the OpenStack DB CA
  # keypair Secret and the "openstack-db-ca-issuer" ClusterIssuer that
  # MariaDB/MaxScale and the Keystone DB-client mTLS path consume
  # The openbao-ca-issuer manifest creates the
  # OpenBao trust-domain CA keypair Secret and the "openbao-ca-issuer"
  # ClusterIssuer that signs openbao-tls and all openbao client certs
  # These resources are also part of the infrastructure
  # kustomization (applied in Step 5), but OpenBao and MariaDB cannot
  # become Ready until they exist.
  # Order matters:
  #   - selfsigned-cluster-issuer (cluster-issuer.yaml) must exist before
  #     either CA-issuer manifest (their CA Certificates are signed by it).
  #   - openbao-ca-issuer must exist before openbao-tls-cert.yaml (which
  #     references it via issuerRef).
  log "Phase 2: Applying TLS prerequisites (ClusterIssuer + OpenBao CA + OpenBao TLS Certificate + DB CA Issuer)..."
  kubectl apply -f "${REPO_ROOT}/deploy/bases/tls/cluster-issuer.yaml"
  kubectl apply -f "${REPO_ROOT}/deploy/bases/tls/openbao-ca-issuer.yaml"
  kubectl apply -f "${REPO_ROOT}/deploy/bases/tls/openbao-tls-cert.yaml"
  kubectl apply -f "${REPO_ROOT}/deploy/bases/tls/db-ca-issuer.yaml"

  # Phase 3: Wait for remaining HelmReleases now that OpenBao can mount its TLS secret.
  # envoy-gateway is kind-only (deploy/bases/devstack/base/envoy-gateway.yaml) and provides
  # the GatewayClass consumed by Gateway/openstack-gw; gating it here ensures
  # the wait_for_gateway_programmed poll below finds a reconciling controller
  log "Phase 3: Waiting for remaining HelmReleases..."
  # Build the release list dynamically so chaos-mesh is only awaited when the
  # opt-in overlay was applied. The surviving non-chaos order is
  # preserved exactly as before; garage-operator and openbao-operator are
  # appended as the last base releases, and chaos-mesh after them, to avoid
  # moving any other release's relative position. openbao is namespace-qualified
  # because ALLOW_PRE_RELOCATION=true keeps the retired openbao-system copy
  # alongside the new one, and a bare name matching two namespaces cannot be
  # waited on.
  local helm_releases=(prometheus-operator-crds shared-services/openbao mariadb-operator-crds mariadb-operator external-secrets memcached-operator envoy-gateway garage-operator openbao-operator)
  if [[ "${WITH_CHAOS_MESH}" == "true" ]]; then
    helm_releases+=(chaos-mesh)
  fi
  # kube-prometheus-stack is appended last so the relative
  # ordering of the nine base releases (and chaos-mesh) is preserved exactly.
  local release_wait_timeout="${HELMRELEASE_TIMEOUT}"
  if [[ "${WITH_PROMETHEUS}" == "true" ]]; then
    helm_releases+=(kube-prometheus-stack)
    # The monitoring stack is heavy (prometheus + grafana + alertmanager +
    # operator); on a loaded 4-vCPU runner it was still Progressing at the 600s
    # mark. Give the wait more headroom, but never shorten a caller-pinned
    # HELMRELEASE_TIMEOUT that is already larger..
    if [[ "${release_wait_timeout}" -lt 1200 ]]; then
      release_wait_timeout=1200
    fi
  fi
  # metrics-server is appended last (after chaos-mesh and kube-prometheus-stack)
  # so the relative ordering of the nine base releases is preserved exactly.
  if [[ "${WITH_METRICS_SERVER}" == "true" ]]; then
    helm_releases+=(metrics-server)
  fi
  # vertical-pod-autoscaler follows metrics-server, which WITH_VPA implies.
  if [[ "${WITH_VPA}" == "true" ]]; then
    helm_releases+=(vertical-pod-autoscaler)
  fi
  # frr-k8s follows vertical-pod-autoscaler, so the relative ordering of the
  # base releases and the earlier opt-ins is preserved exactly.
  if [[ "${WITH_FRR_K8S}" == "true" ]]; then
    helm_releases+=(frr-k8s)
  fi
  # dizzy-victoria-metrics and dizzy-grafana are appended last so the relative
  # ordering of the base releases is preserved exactly. wait_for_helmreleases
  # resolves each release's namespace dynamically, so the names suffice.
  if [[ "${WITH_DIZZY}" == "true" ]]; then
    helm_releases+=(dizzy-victoria-metrics dizzy-grafana)
  fi
  # csi-driver-nfs is appended last so the relative ordering of the base
  # releases is preserved. wait_for_helmreleases resolves the release's
  # namespace (kube-system) dynamically, so the bare name suffices.
  if [[ "${WITH_NFS}" == "true" ]]; then
    helm_releases+=(csi-driver-nfs)
  fi
  # rook-ceph is appended last for the same reason. Its chart installs the
  # Rook CRDs, so a Ready release here precedes the CRD wait of Step 5.
  if [[ "${WITH_CEPH}" == "true" ]]; then
    helm_releases+=(rook-ceph)
  fi
  wait_for_helmreleases "${release_wait_timeout}" "${helm_releases[@]}"

  # Phase 3b: the RabbitMQ Cluster Operator arrives through a Flux Kustomization
  # (deploy/bases/operators/releases/rabbitmq-cluster-operator.yaml), which
  # wait_for_helmreleases cannot see. It hard-fails on every run, where the
  # k-orc wait further down does so only on the CONTROLPLANE_OPERATORS=flux
  # path: the c5c3 ControlPlane projects a RabbitmqCluster for
  # spec.infrastructure.messaging, so the CRD and the operator have to be on
  # every cluster this script provisions. Its Issuer/Certificate apply needs
  # cert-manager, which Phase 1 already waited for.
  log "Phase 3b: Waiting for the rabbitmq-cluster-operator Kustomization..."
  if ! kubectl wait kustomization/rabbitmq-cluster-operator -n flux-system \
    --for=condition=Ready --timeout="${HELMRELEASE_TIMEOUT}s"; then
    log "ERROR: kustomization/rabbitmq-cluster-operator did not become Ready within ${HELMRELEASE_TIMEOUT}s."
    kubectl get kustomization -n flux-system 2>/dev/null || true
    exit 1
  fi
  log "rabbitmq-cluster-operator Kustomization is Ready."

  # The RabbitMQ Messaging Topology Operator arrives the same way
  # (deploy/bases/operators/releases/messaging-topology-operator.yaml) and depends
  # on the Cluster Operator's Kustomization. It serves the Vhost, User and
  # Permission CRDs RabbitMQVhost orders are provisioned through, so it is on
  # every cluster this script provisions as well.
  log "Phase 3b: Waiting for the messaging-topology-operator Kustomization..."
  if ! kubectl wait kustomization/messaging-topology-operator -n flux-system \
    --for=condition=Ready --timeout="${HELMRELEASE_TIMEOUT}s"; then
    log "ERROR: kustomization/messaging-topology-operator did not become Ready within ${HELMRELEASE_TIMEOUT}s."
    kubectl get kustomization -n flux-system 2>/dev/null || true
    exit 1
  fi
  log "messaging-topology-operator Kustomization is Ready."

  # The Flux `images:` overrides in
  # deploy/bases/operators/releases/rabbitmq-cluster-operator.yaml and
  # deploy/bases/operators/releases/messaging-topology-operator.yaml key on the
  # image NAME upstream's ./config/installation resolves to, and kustomize
  # silently NO-OPS when no resource matches that name. If upstream re-points a
  # base at a different image (the Cluster Operator already moved once), the
  # override matches nothing, kustomize reports no error, and the cluster runs
  # the mutable `latest` tag for a controller holding cluster-wide RBAC over
  # RabbitmqClusters, StatefulSets and Secrets. Nothing in the release file's
  # diff shows that; the rendered Deployment does, so assert the digest pin on
  # the object that actually ran. rabbitmq-system is the namespace both upstream
  # bases declare and namespace every resource into, so every image running
  # there is one that one of the two overrides has to have reached.
  local rabbit_image rabbit_image_seen=false
  for rabbit_image in $(kubectl get deployment -n rabbitmq-system \
    -o 'jsonpath={.items[*].spec.template.spec.containers[*].image}'); do
    rabbit_image_seen=true
    if [[ "${rabbit_image}" != *"@sha256:"* ]]; then
      log "ERROR: a rabbitmq-system image is not digest-pinned: ${rabbit_image}"
      log "       The spec.images override in deploy/bases/operators/releases/rabbitmq-cluster-operator.yaml"
      log "       or deploy/bases/operators/releases/messaging-topology-operator.yaml no longer matches"
      log "       the image name upstream's ./config/installation resolves to."
      exit 1
    fi
    log "rabbitmq-system image is digest-pinned: ${rabbit_image}"
  done
  if [[ "${rabbit_image_seen}" != "true" ]]; then
    log "ERROR: no Deployment found in namespace rabbitmq-system; the digest pin"
    log "       of the RabbitMQ operator images could not be verified."
    exit 1
  fi

  if [[ "${WITH_DIZZY}" == "true" ]]; then
    local dizzy_grafana_url="https://dizzy.${PUBLIC_SUFFIX}"
    if [[ "${PUBLIC_PORT}" != "443" ]]; then
      dizzy_grafana_url="${dizzy_grafana_url}:${PUBLIC_PORT}"
    fi
    log "dizzy Grafana: ${dizzy_grafana_url} (anonymous read-only; dashboards land once a dizzy soak exports metrics)"
  fi

  # with kube-prometheus-stack Ready, flip the operator charts'
  # monitoring.serviceMonitor.enabled to true so Prometheus picks up the
  # metrics targets. Runs only when WITH_PROMETHEUS=true to keep the default
  # Quick Start free of monitoring-coreos-com CRD lookups. The horizon-operator
  # HelmRelease exists on every path: suspended on the default kind base
  # (durable-but-inert patch + skipped wait) and un-suspended under
  # WITH_CONTROLPLANE (patch + Ready wait), which is what makes the horizon
  # metrics guide's kind tip true.
  if [[ "${WITH_PROMETHEUS}" == "true" ]]; then
    enable_operator_servicemonitor keystone-operator keystone-system "${HELMRELEASE_TIMEOUT}"
    enable_operator_servicemonitor horizon-operator horizon-system "${HELMRELEASE_TIMEOUT}"
    enable_operator_servicemonitor glance-operator glance-system "${HELMRELEASE_TIMEOUT}"
    enable_operator_servicemonitor placement-operator placement-system "${HELMRELEASE_TIMEOUT}"
    enable_operator_servicemonitor barbican-operator barbican-system "${HELMRELEASE_TIMEOUT}"
    enable_operator_servicemonitor ovn-operator ovn-system "${HELMRELEASE_TIMEOUT}"
    enable_operator_servicemonitor neutron-operator neutron-system "${HELMRELEASE_TIMEOUT}"
    enable_operator_servicemonitor cinder-operator cinder-system "${HELMRELEASE_TIMEOUT}"
    enable_operator_servicemonitor nova-operator nova-system "${HELMRELEASE_TIMEOUT}"
  fi

  # Step 5: Apply infrastructure kustomize overlay (CRD-dependent resources)
  log "=== Step 5/8: Apply infrastructure kustomize overlay ==="

  # Wait for operator CRDs to be registered before applying CRD-dependent
  # resources. HelmRelease Ready does not guarantee CRDs are available in
  # the API server — the operator pods may still be starting.
  # envoyproxies.gateway.envoyproxy.io is installed by the envoy-gateway
  # HelmRelease (Phase 3 above) and is required by the EnvoyProxy CR in
  # deploy/overlays/kind/infrastructure/envoy-nodeport.yaml.
  # openbaoclusters.openbao.org is registered by the openbao-operator
  # HelmRelease (Phase 3 above); waiting on it keeps the overlay apply from
  # racing that registration.
  # rabbitmqclusters.rabbitmq.com is registered by the rabbitmq-cluster-operator
  # Kustomization (Phase 3b above); the c5c3 operator watches it under a
  # discovery guard and restarts when it appears later, so waiting here keeps a
  # WITH_CONTROLPLANE deploy from paying that restart.
  # vhosts, users and permissions.rabbitmq.com are registered by the
  # messaging-topology-operator Kustomization (Phase 3b above) and are the kinds
  # the RabbitMQVhost order kind provisions through; the c5c3 operator guards
  # their watches the same way.
  wait_for_crds "${POD_TIMEOUT}" \
    memcacheds.memcached.c5c3.io \
    clustersecretstores.external-secrets.io \
    externalsecrets.external-secrets.io \
    mariadbs.k8s.mariadb.com \
    envoyproxies.gateway.envoyproxy.io \
    garageclusters.garage.rajsingh.info \
    garagebuckets.garage.rajsingh.info \
    garagekeys.garage.rajsingh.info \
    openbaoclusters.openbao.org \
    rabbitmqclusters.rabbitmq.com \
    vhosts.rabbitmq.com \
    users.rabbitmq.com \
    permissions.rabbitmq.com

  # Invalidate kubectl's client-side discovery cache so that the newly
  # registered CRDs are visible to kubectl apply.
  kubectl api-resources > /dev/null 2>&1 || true

  # The sizing measurement puts a VPA on every workload, the database
  # StatefulSet included. The recommender accepts only a targetRef that is the
  # topmost well-known or scalable controller, and the MariaDB CRD serves a
  # scale subresource without a labelSelectorPath: a VPA on the StatefulSet is
  # ConfigUnsupported because its MariaDB owner is scalable, and a VPA on the
  # MariaDB finds no pod selector. Dropping the subresource on the kind cluster
  # makes the StatefulSet the topmost controller. Nothing in the kind stack
  # scales a MariaDB through /scale, and the mariadb-operator-crds HelmRelease
  # has no drift detection that would restore it before a chart upgrade.
  if [[ "${WITH_VPA}" == "true" ]]; then
    kubectl get crd mariadbs.k8s.mariadb.com -o json \
      | jq 'del(.spec.versions[].subresources.scale)' \
      | kubectl replace -f - > /dev/null
    log "MariaDB CRD scale subresource removed for the VPA recommender (WITH_VPA=true)."
  fi

  if [[ "${WITH_CONTROLPLANE}" == "true" ]]; then
    # The c5c3 ControlPlane provisions MariaDB/Memcached itself (managed mode), so
    # render the infrastructure overlay and drop those two CRs before applying —
    # the TLS issuers, OpenBao certs, and Gateway certs are still required.
    #
    # Also drop the three standalone-shim ExternalSecrets (keystone-admin,
    # keystone-db, mariadb-root-password). They are pinned to the DEFAULT
    # identity's OpenBao paths (openstack/controlplane), but WITH_CONTROLPLANE
    # seeds per-CR paths for openstack/${CONTROLPLANE_NAME} instead (see the
    # KORC_CONTROLPLANES export below) — so with a non-default CONTROLPLANE_NAME
    # the shims have no seeded source and would sit in SecretSyncedError forever.
    # The ControlPlane path does not use them anyway: the c5c3 operator projects
    # per-ControlPlane credential ExternalSecrets and the ControlPlane provisions
    # its own MariaDB root password. Step 8's shim wait is skipped to match.
    kubectl kustomize "${OVERLAY_ROOT}/infrastructure" \
      | yq eval 'select(.kind != "MariaDB" and .kind != "Memcached" and (.kind != "ExternalSecret" or (.metadata.name != "keystone-admin" and .metadata.name != "keystone-db" and .metadata.name != "mariadb-root-password")))' - \
      | render_envoy_proxy \
      | kubectl apply -f -
    log "Infrastructure overlay applied WITHOUT MariaDB/Memcached and the standalone-shim ExternalSecrets (WITH_CONTROLPLANE=true; the ControlPlane provisions them)."
  elif [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
    kubectl kustomize "${OVERLAY_ROOT}/infrastructure" | render_envoy_proxy | kubectl apply -f -
    log "Infrastructure kustomize overlay applied."
  else
    kubectl apply -k "${OVERLAY_ROOT}/infrastructure"
    log "Infrastructure kustomize overlay applied."
  fi

  # Opt-in lab Ceph, second half: the CephCluster, its pools and clients, the
  # toolbox and both halves of the key hand-off, the ceph/cluster/ of the
  # overlay root. Their kinds come from the chart Phase 3 waited for. The
  # SecretStores reach an OpenBao that Step 7 has yet to initialise; ESO
  # retries them, and sync_ceph_client_keys forces them after Step 8.
  if [[ "${WITH_CEPH}" == "true" ]]; then
    wait_for_crds "${POD_TIMEOUT}" cephclusters.ceph.rook.io cephblockpools.ceph.rook.io cephclients.ceph.rook.io
    kubectl apply -k "${OVERLAY_ROOT}/ceph/cluster"
    log "Ceph cluster overlay ${OVERLAY_ROOT}/ceph/cluster applied (WITH_CEPH=true)."
  fi

  # The message-bus overlay lands after Step 5, where both of its prerequisites
  # are established: the `openstack` namespace (Step 3's base overlay) and the
  # rabbitmqclusters.rabbitmq.com CRD (Phase 3b's cluster-operator wait, pinned
  # by the wait_for_crds call above). The AllReplicasReady wait is a hard gate:
  # a suite that asked for the broker and got an unready one has no bus at all.
  if [[ "${WITH_MESSAGING}" == "true" ]]; then
    kubectl apply -k "${REPO_ROOT}/deploy/bases/messaging"
    log "Message bus overlay applied (WITH_MESSAGING=true)."
    wait_for_rabbitmqcluster shared-rabbitmq openstack "${POD_TIMEOUT}"
  fi

  # The external overlay's Gateway terminates with a certificate for the
  # address its Service gets, which this issues once the address is there.
  if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
    configure_public_gateway
  fi

  # Gateway/openstack-gw can only report Programmed=True after the
  # EnvoyProxy CR (applied via the infrastructure overlay above) binds
  # its parametersRef on GatewayClass/envoy — so this wait must run
  # AFTER Step 5, not between Phase 3 and Step 5. Downstream HTTPRoute
  # resources (operator-created from the Keystone CR's spec.gateway) need a
  # Programmed listener to bind to.
  wait_for_gateway_programmed openstack-gw openstack "${HELMRELEASE_TIMEOUT}"

  # Step 6: Wait for OpenBao pod to be Running (not Ready — it becomes Ready
  # only after init+unseal in Step 7).
  log "=== Step 6/8: Wait for OpenBao pods ==="
  wait_for_pods_running "${OPENBAO_NAMESPACE}" "app.kubernetes.io/name=openbao" "${POD_TIMEOUT}"

  # Step 7: OpenBao bootstrap (init, unseal, configure)
  log "=== Step 7/8: OpenBao bootstrap ==="
  # WITH_CONTROLPLANE: the bootstrap (write-bootstrap-secrets.sh, run inside
  # openbao_bootstrap below) seeds the per-ControlPlane Model B admin password on
  # per-CR OpenBao paths.
  #
  # DECISION the default deployment's ControlPlane identity is
  # "openstack/${CONTROLPLANE_NAME}". The ControlPlane CR always lives in the
  # "openstack" namespace (deploy/overlays/kind/controlplane/controlplane.yaml; there is no
  # CONTROLPLANE_NAMESPACE knob), and its name is CONTROLPLANE_NAME (default
  # "controlplane"). Export it as KORC_CONTROLPLANES so write-bootstrap-secrets.sh
  # seeds bootstrap/openstack/${CONTROLPLANE_NAME}-keystone/admin — the exact path
  # the keystone-operator Model B rotation PushSecret targets. KORC_CONTROLPLANES
  # must therefore track CONTROLPLANE_NAME. With the default CONTROLPLANE_NAME this
  # equals write-bootstrap-secrets.sh's built-in KORC_CONTROLPLANES default
  # ("openstack/controlplane"), so the canonical single-CR deploy path is unchanged.
  # Reviewer: please verify.
  # the K-ORC clouds.yaml is now seeded by the operator (reconcileKORC →
  # seedBootstrapCloudsYAML), which also derives the in-cluster auth_url itself, so
  # the shell stack no longer seeds it or exports a K-ORC auth_url override.
  # (The admin-password ExternalSecret is now operator-projected per-ControlPlane
  # (reconcileAdminPassword); the kind overlay shim
  # (deploy/bases/devstack/infrastructure/keystone-admin-externalsecret.yaml) pins the
  # default identity. A non-default CONTROLPLANE_NAME therefore does NOT seed that
  # shim's source path, so on the ControlPlane path the three standalone-shim
  # ExternalSecrets are dropped from the overlay apply and skipped in Step 8
  # rather than re-pointed — see the overlay-apply and Step 8 blocks below. The
  # K-ORC clouds.yaml ExternalSecret is likewise created per-CR by the operator
  # and needs no manifest edit.)
  if [[ "${WITH_CONTROLPLANE}" == "true" ]]; then
    export KORC_CONTROLPLANES="openstack/${CONTROLPLANE_NAME}"
  fi
  openbao_init_unseal
  openbao_bootstrap

  # Wait for OpenBao to become Ready after unseal
  wait_for_pods "${OPENBAO_NAMESPACE}" "app.kubernetes.io/name=openbao" "${POD_TIMEOUT}"

  # The ClusterSecretStore was applied in Step 5, before OpenBao was
  # initialised and unsealed (Step 7). ESO's first store validation therefore
  # failed against a down/sealed OpenBao and the controller entered an
  # exponential backoff that can outlast EXTERNALSECRET_TIMEOUT. Bump an
  # annotation to force an immediate re-validation now that OpenBao is up, wait
  # for the store to report Ready, then force-sync the dependent
  # ExternalSecrets so Step 8 does not race ESO's backoff. Same
  # apply-before-dependency reason as the MariaDB reconcile-trigger below.
  local now
  now=$(date +%s)
  log "Forcing ESO ClusterSecretStore re-validation..."
  kubectl annotate clustersecretstore/openbao-cluster-store \
    "deploy.c5c3.io/reconcile-trigger=${now}" --overwrite || true
  kubectl wait clustersecretstore/openbao-cluster-store \
    --for=condition=Ready --timeout="${POD_TIMEOUT}s" || true

  # The standalone-shim ExternalSecrets (keystone-admin, keystone-db,
  # mariadb-root-password) are only applied — and only have a seeded OpenBao
  # source — on the non-ControlPlane path. WITH_CONTROLPLANE drops them from the
  # overlay apply above and seeds per-CR paths for openstack/${CONTROLPLANE_NAME}
  # instead, so there is nothing to force-sync or wait for here; the
  # per-ControlPlane credential ExternalSecrets are projected and verified later
  # by the c5c3 operator and the chain E2E suite.
  if [[ "${WITH_CONTROLPLANE}" == "true" ]]; then
    log "=== Step 8/8: Skipping standalone ExternalSecret wait (WITH_CONTROLPLANE=true) ==="
  else
    # The standalone keystone-db ExternalSecret authenticates through the
    # per-tenant store (openbao-tenant-store), the enforced default since #606 —
    # the shared cluster store no longer grants any read on openstack/keystone/*.
    # There is no c5c3 operator on the standalone path to provision that store, so
    # create its in-cluster half (the eso-tenant-auth ServiceAccount, the mTLS
    # client Certificate, and the namespaced SecretStore) here, then force its ESO
    # re-validation so keystone-db can sync below. keystone-admin and
    # mariadb-root-password stay on the shared store (bootstrap/infrastructure reads).
    log "Provisioning the per-tenant OpenBao store for the standalone openstack namespace..."
    bash "${REPO_ROOT}/deploy/bases/shared-openbao/bootstrap/setup-eso-tenant.sh" openstack
    kubectl annotate secretstore/openbao-tenant-store -n openstack \
      "deploy.c5c3.io/reconcile-trigger=${now}" --overwrite || true
    kubectl wait secretstore/openbao-tenant-store -n openstack \
      --for=condition=Ready --timeout="${POD_TIMEOUT}s" || true

    log "Forcing standalone ExternalSecret re-sync..."
    for es in keystone-admin keystone-db mariadb-root-password; do
      kubectl annotate "externalsecret/${es}" -n openstack \
        "force-sync=${now}" --overwrite || true
    done

    # Step 8: Wait for ExternalSecrets to sync
    log "=== Step 8/8: Wait for ExternalSecrets ==="
    wait_for_externalsecrets "openstack" "${EXTERNALSECRET_TIMEOUT}" \
      keystone-admin keystone-db mariadb-root-password
  fi

  # Proving OpenBao instance (deploy/bases/devstack/infrastructure/openbao-instance.yaml).
  # Same apply-before-dependency reason as the Garage block below: Step 5 applies
  # the CR before Step 7 seeds its unseal key in OpenBao.
  #
  # The adoption choreography exists because the openbao-operator blind-creates
  # the fixed-name Secret openbao-instance-unseal-key (Immutable, random key) on
  # its first reconcile, and accepts a pre-existing one only against an ownership
  # proof. The overlay therefore applies the CR paused; here the seeded key is
  # synced into that Secret, the proof is attached, and only then is the CR
  # un-paused, so the operator adopts the key custodied in the management
  # OpenBao.
  #
  # The proof is a controller ownerReference to the CR, NOT the operator's
  # openbao.org/owner-uid annotation. The operator accepts either one, but its
  # own ValidatingAdmissionPolicy openbao-lock-managed-resource-mutations
  # reserves that annotation for its own ServiceAccounts and denies every other
  # writer — clusterwide, at failurePolicy: Fail, and without restricting itself
  # to resources the operator already manages. An annotate here is rejected, so
  # the ownerReference is the only proof this script can attach.
  #
  # This runs BEFORE the Garage block and its readiness wait is collected after
  # it: the instance depends on nothing Garage provides, and everything the
  # un-pause starts (image pull, PVC bind, the two cert-manager Secrets,
  # self-init, unseal) is wall-clock on every deploy otherwise.
  #
  # The ExternalSecret is refreshPolicy: CreatedOnce, so this annotation only
  # breaks ESO's backoff from the Step 5 apply against a still-sealed OpenBao —
  # it cannot re-materialize the key of a live instance (that would seal it
  # permanently).
  log "Forcing openbao-instance unseal-key ExternalSecret sync..."
  kubectl annotate externalsecret/openbao-instance-unseal-key -n openstack \
    "force-sync=${now}" --overwrite || true
  wait_for_externalsecrets "openstack" "${EXTERNALSECRET_TIMEOUT}" \
    openbao-instance-unseal-key

  # Attach the ownership proof to the ESO-materialized Secret so the operator
  # adopts it, then un-pause. The ExternalSecret is creationPolicy: Orphan for
  # exactly this reason: an object carries at most one controller
  # ownerReference, so ESO must leave that slot free.
  local openbao_instance_uid
  openbao_instance_uid=$(kubectl get openbaocluster openbao-instance -n openstack \
    -o jsonpath='{.metadata.uid}')
  kubectl patch secret openbao-instance-unseal-key -n openstack --type merge \
    -p "{\"metadata\":{\"ownerReferences\":[{\"apiVersion\":\"openbao.org/v1alpha1\",\"kind\":\"OpenBaoCluster\",\"name\":\"openbao-instance\",\"uid\":\"${openbao_instance_uid}\",\"controller\":true,\"blockOwnerDeletion\":true}]}}"

  # The instance's API-server egress, resolved from the live cluster and applied in
  # the SAME patch as the un-pause, so the operator's very first reconcile already
  # renders the API-server rules. See resolve_api_server_egress for why the
  # addresses are not enough on their own.
  resolve_api_server_egress
  log "Pinning the instance's API-server egress to ${API_SERVER_ENDPOINT_IPS} on port ${API_SERVER_PORT}..."

  # A JSON merge patch merges objects key by key, so spec.network.trustedIngressPeers
  # from the overlay survives. A later `kubectl apply -k` re-run cannot drop the
  # fields either: they appear in neither the overlay nor the last-applied annotation.
  kubectl patch openbaocluster openbao-instance -n openstack --type merge \
    -p "{\"spec\":{\"network\":{\"apiServerEndpointIPs\":${API_SERVER_ENDPOINT_IPS},\"egressRules\":${API_SERVER_EGRESS_RULES}},\"paused\":false}}"

  # Garage object store (S3 backend for the Glance e2e suites). Its
  # GarageCluster/GarageBucket/GarageKey CRs live in shared-services and are
  # applied, like the three ESO ExternalSecrets below, on BOTH paths — they are
  # not among the MariaDB/Memcached/standalone-shim resources the
  # WITH_CONTROLPLANE overlay filter drops — so this readiness block runs
  # unconditionally. garage-admin-token and garage-s3-credentials in
  # shared-services feed the GarageCluster's admin token and the GarageKey
  # import; the retained garage-s3-credentials in openstack serves the Glance
  # consumers. All three read the OpenBao paths
  # bootstrap/openstack/garage/{admin-token,s3-credentials} through the shared
  # cluster store (re-validated above on both paths); force a re-sync now that
  # OpenBao is up, the same reason as the standalone shims above.
  log "Forcing Garage ExternalSecret re-sync..."
  for es in garage-admin-token garage-s3-credentials; do
    kubectl annotate "externalsecret/${es}" -n shared-services \
      "force-sync=${now}" --overwrite || true
  done
  kubectl annotate externalsecret/garage-s3-credentials -n openstack \
    "force-sync=${now}" --overwrite || true
  wait_for_externalsecrets "shared-services" "${EXTERNALSECRET_TIMEOUT}" \
    garage-admin-token garage-s3-credentials
  wait_for_externalsecrets "openstack" "${EXTERNALSECRET_TIMEOUT}" \
    garage-s3-credentials

  # The GarageCluster CR was applied in Step 5, before its admin-token Secret
  # existed (that Secret is materialized by the ExternalSecret above). The
  # operator may have stopped retrying; patch an annotation to force a new
  # reconciliation now that the Secret is available, then wait for the cluster to
  # reach its terminal healthy phase. "Running" is the operator's fully-
  # operational phase (set once the Admin API is reachable); a storage-backed
  # GarageCluster never advances to the "Ready" phase value, and the operator
  # sets no "Ready" status condition (only health conditions such as
  # QuorumAtRisk), so the wait keys on status.phase rather than a condition.
  log "Triggering GarageCluster re-reconciliation..."
  kubectl patch garagecluster garage -n shared-services --type merge \
    -p "{\"metadata\":{\"annotations\":{\"deploy.c5c3.io/reconcile-trigger\":\"${now}\"}}}" || true
  log "Waiting for the GarageCluster CR to become Running..."
  kubectl wait garagecluster/garage -n shared-services \
    --for=jsonpath='{.status.phase}'=Running --timeout="${POD_TIMEOUT}s"
  log "GarageCluster CR is Running."

  # The openbao-operator runs multi-tenant, so its controller reconciles only in
  # namespaces an OpenBaoTenant has admitted
  # (deploy/bases/devstack/infrastructure/openbao-tenant.yaml). Wait for that onboarding
  # first: in an un-admitted namespace the controller pauses silently at V(1),
  # and the Available wait below would burn its whole timeout on a CR with an
  # empty status. The tenant lives in the operator namespace, the only one whose
  # tenants may override the default LimitRange, and targets openstack.
  log "Waiting for the OpenBaoTenant to be provisioned..."
  kubectl wait openbaotenant/openstack -n openbao-operator-system \
    --for=jsonpath='{.status.provisioned}'=true --timeout="${POD_TIMEOUT}s"
  log "OpenBaoTenant is provisioned."

  # Collect the readiness of the proving OpenBao instance un-paused above.
  log "Waiting for the OpenBaoCluster CR to become Available..."
  kubectl wait openbaocluster/openbao-instance -n openstack \
    --for=condition=Available --timeout="${POD_TIMEOUT}s"
  log "OpenBaoCluster CR is Available."

  # The lab Ceph: its OSDs prepared while Steps 6 to 8 ran. The key sync needs
  # the roles Step 7 wrote and the client Secrets Rook writes once the Ceph is
  # up, so it runs after the health wait.
  if [[ "${WITH_CEPH}" == "true" ]]; then
    wait_for_ceph_cluster
    sync_ceph_client_keys
  fi

  if [[ "${WITH_CONTROLPLANE}" != "true" ]]; then
    # Trigger MariaDB operator re-reconciliation.
    # The MariaDB CR was applied in Step 5 before the root password Secret
    # existed (it is created by ExternalSecrets in this step). The operator
    # may have stopped retrying; patching an annotation forces a new
    # reconciliation now that the Secret is available.
    log "Triggering MariaDB CR re-reconciliation..."
    kubectl patch mariadb openstack-db -n openstack --type merge \
      -p "{\"metadata\":{\"annotations\":{\"deploy.c5c3.io/reconcile-trigger\":\"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"}}}"

    # Wait for MariaDB to become Ready before declaring deployment complete.
    log "Waiting for MariaDB CR to become Ready..."
    kubectl wait mariadb/openstack-db -n openstack \
      --for=condition=Ready --timeout="${POD_TIMEOUT}s"
    log "MariaDB CR is Ready."
  else
    # WITH_CONTROLPLANE: the shared MariaDB/Memcached are NOT created here — the
    # ControlPlane provisions them. Bring up the operator stack so a ControlPlane
    # CR can reconcile; whether that CR is applied here or by hand depends on
    # WITH_CONTROLPLANE_CR (default: by hand — see the ControlPlane Quick Start).
    # operators_awaited turns true once the operator waits below have run; the
    # by-hand endings probe the cluster's admission only then.
    local operators_awaited=false
    log "=== WITH_CONTROLPLANE: bringing up the c5c3 ControlPlane stack ==="
    if [[ "${CONTROLPLANE_OPERATORS}" == "flux" ]]; then
      # Remove suspension from Flux HelmReleases
      kubectl patch helmrelease/keystone-operator -n keystone-system --type merge \
        -p '{"spec":{"suspend":false}}' 2>/dev/null || true

      # Step 3 lifted the k-orc Kustomization.
      # This wait hard-fails: the c5c3-operator watches the K-ORC kinds
      # unconditionally and cannot start without their CRDs, so continuing
      # would end a "successful" run with a crash-looping operator. The source
      # is printed too, because the Kustomization cannot apply while its
      # GitRepository has no artifact.
      if ! kubectl wait kustomization/k-orc -n flux-system \
        --for=condition=Ready --timeout="${HELMRELEASE_TIMEOUT}s"; then
        log "ERROR: kustomization/k-orc did not become Ready within ${HELMRELEASE_TIMEOUT}s; the c5c3-operator cannot start without the K-ORC CRDs."
        kubectl get gitrepository/k-orc kustomization/k-orc -n flux-system 2>/dev/null || true
        exit 1
      fi

      # The devstack base applies the c5c3-operator release suspended; this resumes it.
      kubectl patch helmrelease/c5c3-operator -n c5c3-system --type merge \
        -p '{"spec":{"suspend":false}}' 2>/dev/null || true

      # The nine service operators and the c5c3-operator must be Ready, and one
      # CRD per operator registered, before a ControlPlane or an OVNCentral can
      # be admitted. The CRD list is fixed instead of read from the chart
      # directories: Flux installs the published charts, which can lag this
      # checkout. INFRA_ONLY=true keeps every operator suspended, so nothing
      # here could become Ready in that mode.
      if [[ "${INFRA_ONLY}" != "true" ]]; then
        wait_for_helmreleases "${HELMRELEASE_TIMEOUT}" \
          keystone-system/keystone-operator horizon-system/horizon-operator \
          glance-system/glance-operator placement-system/placement-operator \
          barbican-system/barbican-operator ovn-system/ovn-operator \
          neutron-system/neutron-operator cinder-system/cinder-operator \
          nova-system/nova-operator c5c3-system/c5c3-operator
        wait_for_crds "${POD_TIMEOUT}" \
          controlplanes.c5c3.io \
          keystones.keystone.openstack.c5c3.io \
          horizons.horizon.openstack.c5c3.io \
          glances.glance.openstack.c5c3.io \
          placements.placement.openstack.c5c3.io \
          barbicans.barbican.openstack.c5c3.io \
          ovncentrals.ovn.openstack.c5c3.io \
          neutrons.neutron.openstack.c5c3.io \
          cinders.cinder.openstack.c5c3.io \
          novas.nova.openstack.c5c3.io
        operators_awaited=true
      else
        log "  Skipping the operator waits and the admission probe (INFRA_ONLY=true; this cluster runs no CobaltCore OpenStack operator)."
      fi

      # The projected Keystone references ghcr.io/c5c3/keystone:<release>; preload it
      # so kind need not pull it in-cluster. Best-effort — the image is public on GHCR.
      if [[ "${EXTERNAL_CLUSTER}" != "true" ]]; then
        local cp_release="2026.1"
        if docker pull "ghcr.io/c5c3/keystone:${cp_release}" >/dev/null 2>&1; then
          kind load docker-image "ghcr.io/c5c3/keystone:${cp_release}" --name "${CLUSTER_NAME}" >/dev/null 2>&1 || true
          log "  Preloaded ghcr.io/c5c3/keystone:${cp_release} into kind."
        fi
      else
        log "  Skipping the Keystone image preload (EXTERNAL_CLUSTER=true; the cluster pulls from GHCR itself)."
      fi
    else
      # CONTROLPLANE_OPERATORS=external: the Flux stack is suspended and the
      # operators + service/client images are provided by the caller (the
      # e2e-controlplane CI job deploys keystone-operator + c5c3-operator via
      # hack/ci-deploy-operator.sh, K-ORC via hack/ci-deploy-korc.sh, and loads
      # keystone:2026.1 / tempest:2026.1 into kind). Skip the Flux waits and the
      # published-image preload — the suspended releases would never report Ready.
      log "  ControlPlane operators provided externally (CONTROLPLANE_OPERATORS=external);"
      log "  skipping Flux HelmRelease/Kustomization waits and the published-image preload."
    fi

    if [[ "${WITH_CONTROLPLANE_CR}" == "true" ]]; then
      # Render the ControlPlane overlay; when the public port is not 443 (a
      # KIND_HOST_PORT override, or the 8443 port-forward of the external-cluster
      # mode), inject it into spec.services.keystone.publicEndpoint so Keystone
      # advertises the externally reachable URL. The checked-in CR omits publicEndpoint on purpose: at
      # the default port 443 the operator derives https://keystone.127-0-0-1.nip.io/v3
      # from the gateway hostname, so no rewrite is needed. This mirrors the
      # render_kind_config host-port discipline (yq is a hard dependency on this path).
      local cp_manifest
      cp_manifest="$(mktemp)"
      kubectl kustomize "${REPO_ROOT}/deploy/overlays/kind/controlplane" > "${cp_manifest}"
      # The bundled CR is named "controlplane"; honour a CONTROLPLANE_NAME override
      # so the applied CR matches the {name}-keystone auth_url seeded above. Scope by
      # the original name so a growing overlay is not blindly renamed.
      if [[ "${CONTROLPLANE_NAME}" != "controlplane" ]]; then
        CONTROLPLANE_NAME="${CONTROLPLANE_NAME}" yq -i \
          '(select(.kind == "ControlPlane" and .metadata.name == "controlplane") | .metadata.name) = strenv(CONTROLPLANE_NAME)' \
          "${cp_manifest}"
        log "  Renamed bundled ControlPlane CR to '${CONTROLPLANE_NAME}' (CONTROLPLANE_NAME override)."
      fi
      if [[ "${PUBLIC_PORT}" != "443" ]]; then
        # Name-scope the rewrite to the CR we just (possibly) renamed so adding
        # further ControlPlanes to the overlay does not get silently rewritten
        # with this hostname/port.
        PUBLIC_PORT="${PUBLIC_PORT}" CONTROLPLANE_NAME="${CONTROLPLANE_NAME}" yq -i \
          '(select(.kind == "ControlPlane" and .metadata.name == strenv(CONTROLPLANE_NAME)) | .spec.services.keystone.publicEndpoint) = "https://keystone.127-0-0-1.nip.io:" + strenv(PUBLIC_PORT) + "/v3"' \
          "${cp_manifest}"
        log "  Set ControlPlane publicEndpoint to https://keystone.127-0-0-1.nip.io:${PUBLIC_PORT}/v3 (public port ${PUBLIC_PORT})."
      fi
      # The external mode's Gateway answers for the suffix of its own address
      # (configure_public_gateway), so the bundled CR's hostnames move there.
      if [[ "${PUBLIC_SUFFIX}" != "127-0-0-1.nip.io" ]]; then
        local cp_public
        cp_public="$(mktemp)"
        sed "s/127-0-0-1\.nip\.io/${PUBLIC_SUFFIX}/g" "${cp_manifest}" >"${cp_public}"
        mv "${cp_public}" "${cp_manifest}"
        log "  Moved the ControlPlane's hostnames onto the Gateway's ${PUBLIC_SUFFIX}."
      fi

      # Pin the backing-service knobs that are set onto the bundled CR. The
      # bundled CR names spec.sizing.profile: Minimal, which already sizes the
      # backing services for one node; a set knob (CONTROLPLANE_DB_REPLICAS /
      # CONTROLPLANE_CACHE_REPLICAS / CONTROLPLANE_DB_STORAGE) overrides its field
      # without editing the tracked manifest.
      render_controlplane_replicas "${cp_manifest}"
      log "  Set ControlPlane backing-service footprint: MariaDB replicas=${CONTROLPLANE_DB_REPLICAS:-<profile>} (>1 = Galera) storage=${CONTROLPLANE_DB_STORAGE:-<profile>}, Memcached replicas=${CONTROLPLANE_CACHE_REPLICAS:-<profile>}."

      # Apply the ControlPlane CR once: the admission probe returns only once
      # the API server answers a server-side dry-run of this file, so a
      # failing apply is a real error and ends the run.
      wait_for_controlplane_admission "${WEBHOOK_TIMEOUT}" "${cp_manifest}"
      if ! kubectl apply -f "${cp_manifest}"; then
        rm -f "${cp_manifest}"
        log "ERROR: applying the ControlPlane CR failed (the error is above)."
        exit 1
      fi
      rm -f "${cp_manifest}"
      log "  ControlPlane CR applied (WITH_CONTROLPLANE_CR=true). Watch the chain with:"
      log "    kubectl get controlplane -n openstack -w"
      log "  It provisions MariaDB/Memcached, projects Keystone, mints the K-ORC admin"
      log "  credential, and registers the identity catalog (not awaited here)."

      # Onboard the OpenBao database-engine tenant so managed-mode Keystone — and
      # Glance, when the ControlPlane declares it on the shared managed database —
      # can draw engine-issued (Dynamic) DB credentials (#439). The ControlPlane
      # CR always lives in the openstack namespace; its MariaDB defaults to
      # openstack-db. Idempotent, so it is safe even if a downstream suite also
      # onboards. The e2e-controlplane CI job uses WITH_CONTROLPLANE_CR=false and
      # runs setup-database-tenant.sh from its own chainsaw suite instead.
      openbao_onboard_database_tenant "openstack" "${CONTROLPLANE_NAME}"
    # An external overlay that ships its own OVNCentral and ControlPlane is
    # named instead of the kind CR; the reader applies it by hand.
    elif [[ "${EXTERNAL_CLUSTER}" == "true" && -f "${OVERLAY_ROOT}/controlplane/kustomization.yaml" ]]; then
      if [[ "${operators_awaited}" == "true" ]]; then
        # Probe the manifests the hint below names, so the run ends only once
        # the cluster admits them. Preflight rendered the same directory, so a
        # render failure here means the tree changed during the run.
        local overlay_probe
        overlay_probe="$(mktemp)"
        if ! kubectl kustomize "${OVERLAY_ROOT}/controlplane" >"${overlay_probe}"; then
          rm -f "${overlay_probe}"
          log "ERROR: cannot render ${OVERLAY_ROOT}/controlplane (the error is above)."
          exit 1
        fi
        wait_for_controlplane_admission "${WEBHOOK_TIMEOUT}" "${overlay_probe}"
        rm -f "${overlay_probe}"
      fi
      log "  Operator stack is up. The ControlPlane CR is NOT applied automatically."
      log "  Apply the overlay's OVNCentral and ControlPlane (the CR is named '${CONTROLPLANE_NAME}')"
      log "  with its hostnames moved from 127-0-0-1.nip.io onto the Gateway's ${PUBLIC_SUFFIX}:"
      log "    kubectl kustomize ${OVERLAY_ROOT}/controlplane | sed 's/127-0-0-1\\.nip\\.io/${PUBLIC_SUFFIX}/g' | kubectl apply -f -"
      log "  Then onboard the OpenBao database-engine tenant once MariaDB is Ready"
      log "  (docs/quick-start-controlplane.md, Step 5):"
      log "    deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh openstack ${CONTROLPLANE_NAME}"
    else
      if [[ "${operators_awaited}" == "true" ]]; then
        # Probe the bundled CR the hint below names together with the
        # OVNCentral of docs/quick-start-controlplane.md, Step 3. The lab's
        # ovncentral.yaml is the only tracked copy of that manifest, and
        # tests/unit/deploy/metal_stack_controlplane.bats keeps the two equal.
        wait_for_controlplane_admission "${WEBHOOK_TIMEOUT}" "${REPO_ROOT}/deploy/overlays/kind/controlplane/controlplane.yaml" "${REPO_ROOT}/deploy/overlays/metal-stack/controlplane/ovncentral.yaml"
      fi
      log "  Operator stack is up. The ControlPlane CR is NOT applied automatically —"
      log "  create and apply it yourself (see docs/quick-start-controlplane.md), e.g.:"
      log "    kubectl apply -f deploy/overlays/kind/controlplane/controlplane.yaml"
      log "  Name the CR '${CONTROLPLANE_NAME}' (CONTROLPLANE_NAME must match the applied"
      log "  CR name — the per-CR Model B admin-password bootstrap path and the projected"
      log "  ${CONTROLPLANE_NAME}-keystone Service both derive from it; set CONTROLPLANE_NAME"
      log "  to change it)."
      if [[ "${PUBLIC_PORT}" != "443" ]]; then
        log "  Set spec.services.keystone.publicEndpoint to"
        log "  https://keystone.127-0-0-1.nip.io:${PUBLIC_PORT}/v3 (public port ${PUBLIC_PORT})."
      fi
      log "  Or re-run with WITH_CONTROLPLANE_CR=true to apply the bundled CR for you."
    fi
  fi

  log ""
  log "=========================================="
  log "  Infrastructure deployment complete!"
  log "=========================================="
  if [[ "${EXTERNAL_CLUSTER}" == "true" ]]; then
    # The Gateway was waited for by wait_for_gateway_programmed, so an empty
    # answer here is a lookup hiccup, not a missing Service: print the lookup
    # instead of a name rather than failing a finished run.
    local envoy_svc envoy_target
    envoy_svc="$(kubectl -n envoy-gateway-system get svc \
      -l gateway.envoyproxy.io/owning-gateway-name=openstack-gw \
      -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
    if [[ -n "${envoy_svc}" ]]; then
      envoy_target="svc/${envoy_svc}"
    else
      envoy_target="\"\$(kubectl -n envoy-gateway-system get svc -l gateway.envoyproxy.io/owning-gateway-name=openstack-gw -o name)\""
    fi
    local gateway_secret=""
    if [[ -n "${GATEWAY_CERTIFICATE}" ]]; then
      gateway_secret="$(kubectl get certificate "${GATEWAY_CERTIFICATE#*/}" -n "${GATEWAY_CERTIFICATE%%/*}" \
        -o jsonpath='{.spec.secretName}' 2>/dev/null || true)"
    fi
    if [[ "${EXTERNAL_LOADBALANCER}" == "true" ]]; then
      log "Access: https://keystone.${PUBLIC_SUFFIX}/v3, https://horizon.${PUBLIC_SUFFIX} and the other <service>.${PUBLIC_SUFFIX} hostnames"
      if [[ -n "${PUBLIC_SOURCE_RANGES}" ]]; then
        log "        from ${PUBLIC_SOURCE_RANGES} (PUBLIC_SOURCE_RANGES) and from the cluster's own pods and nodes"
      else
        log "        WARNING: from every source the load balancer admits, the internet on metal-stack; PUBLIC_SOURCE_RANGES=<cidr>,... narrows that"
      fi
    else
      log "Access: sudo --preserve-env=KUBECONFIG kubectl -n envoy-gateway-system port-forward ${envoy_target} ${PUBLIC_PORT}:443"
      log "        then https://keystone.${PUBLIC_SUFFIX}/v3 and the other <service>.${PUBLIC_SUFFIX} hostnames; local port ${PUBLIC_PORT} takes root"
    fi
    log "        trust the lab CA: kubectl get secret ${gateway_secret:-openstack-gw-tls} -n ${GATEWAY_CERTIFICATE%%/*} -o jsonpath='{.data.ca\\.crt}' | base64 -d > lab-ca.pem"
    # VictoriaMetrics has no route on the Gateway; dizzy's OTLP export takes a
    # port-forward, which hack/dizzy.sh expects on localhost:8428.
    if [[ "${WITH_DIZZY}" == "true" ]]; then
      log "dizzy:  kubectl -n dizzy port-forward svc/dizzy-victoria-metrics-server 8428:8428"
      log "        then EXTERNAL_CLUSTER=true make dizzy-keystone, and Grafana at https://dizzy.${PUBLIC_SUFFIX}"
    fi
    if [[ "${WITH_CEPH}" == "true" ]]; then
      log "Ceph:   kubectl -n rook-ceph exec deploy/rook-ceph-tools -- ceph status"
    fi
    log "To tear down: EXTERNAL_CLUSTER=true make teardown-infra"
  else
    log "Cluster: ${CLUSTER_NAME}"
    log "To tear down: make teardown-infra"
  fi
}

# Run main only when executed directly so unit tests (tests/unit/hack/) can
# source this script and exercise individual functions (/).
if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  main "$@"
fi
