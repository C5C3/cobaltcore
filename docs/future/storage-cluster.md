---
title: Storage Cluster
quadrant: infrastructure
---

# Storage Cluster

> **Status: sketch — not implemented.** Carried over in raw form from the
> original
> [C5C3 architecture document](https://c5c3.github.io/C5C3/03-components/04-storage).
> The dedicated storage cluster does not exist in this repository. The
> implemented storage surface is the [Garage S3 object store](../reference/infrastructure/infrastructure-manifests.md#garage-object-store)
> backing Glance multi-store, and the metal-stack lab runs a Rook Ceph in its
> own cluster behind `WITH_CEPH=true`, whose client keys reach the control
> plane through OpenBao and ESO; see
> [Lab Ceph](../reference/infrastructure/infrastructure-manifests.md#lab-ceph).

The original document plans a dedicated bare-metal Kubernetes cluster for
persistent storage, provisioned like the hypervisor cluster via IronCore and
Gardener. It serves RBD block devices to VM disks and volumes, and hands Ceph
client keys to the control-plane services through OpenBao and ESO.

In the
[multi-cluster target picture](../architecture/index.md#the-multi-cluster-target-picture)
this cluster is the one labelled Ceph Storage.

![Five Kubernetes clusters on Garden Linux nodes: CobaltCore Operation and Monitoring, OpenStack Control Plane, Ceph Storage, OpenStack Compute, and OpenStack Network. Gardener manages the clusters, IronCore or metal-stack provisions the bare-metal nodes and manages them out of band. API users call the OpenStack API on the control plane; end users reach the VMs through the network cluster.](../diagrams/cobaltcore-architecture.svg)

## Sketched components

- **Rook Operator** managing the Ceph cluster: MON quorum, OSD provisioning,
  pools, and storage classes.
- **Ceph services**: MON, OSD, RBD for block storage, plus optional RadosGW
  (S3/Swift) and CephFS.
- **External Arbiter Operator** deploying Ceph Monitors into remote clusters
  for stretched-cluster quorum, with `RemoteCluster` and `RemoteArbiter` CRs
  (API group `ceph.c5c3.io`). An optional arbiter cluster at a third site
  hosts a MON without OSDs as the tiebreaker.
- **Prysm**, a storage observability platform running as a RadosGW sidecar:
  SMART disk health, S3 operation logs, quota tracking, and Prometheus
  metrics.

## Open questions

The Cinder operator and its RBD backend are implemented; the
[RBD-backend guide](../guides/cinder/attach-an-rbd-backend.md) describes the
current integration. This sketch does not explain how Cinder would consume
this dedicated Ceph cluster, or how Nova ephemeral storage and Glance RBD
backends would use it. The Ceph credential flow through the implemented
[OpenBao/ESO round-trip](../reference/infrastructure/openbao-bootstrap.md) is
also unexamined.

## Source

- [Storage components](https://c5c3.github.io/C5C3/03-components/04-storage)
- [Storage architecture](https://c5c3.github.io/C5C3/04-architecture/06-storage)
