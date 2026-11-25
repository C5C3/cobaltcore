---
title: Cinder Operator
quadrant: operator
---

# Cinder Operator

The Cinder operator runs the OpenStack block-storage service. The API and
scheduler are rendered for each `Cinder`; a `cinder-volume` process is rendered
for each projected [`CinderBackend`](./cinder-backend-crd.md), and the optional
`cinder-backup` process is rendered when the single attached
[`CinderBackupBackend`](./cinder-backup-backend-crd.md) is projected. All
three kinds live in `cinder.openstack.c5c3.io/v1alpha1`. `Cinder` describes the
service, and the two satellite kinds describe storage: volume backends and one
backup target. Each satellite kind supports the NFS and RBD drivers.

Storage attaches out-of-band, the inverted attachment
[`GlanceBackend`](../glance/glance-backend-crd.md) established: the backend
points at the `Cinder`, so adding or removing storage never edits the `Cinder`
CR.

## Processes

The service has four long-running process types. The API and scheduler are core
workloads; volume services are rendered per projected `CinderBackend`, and the
backup service is rendered only when its single `CinderBackupBackend` is
projected. The `[DEFAULT] host` is the `Cinder` name. The scheduler, each
rendered volume service, and the optional backup service register rows under
the identities shown below; the API registers no row.

| Process | Workload | Identity | What it does |
| --- | --- | --- | --- |
| uWSGI on `cinder.wsgi.api` | the `{name}` Deployment | `{name}` (registers no row) | The block-storage API on port 8776 |
| `cinder-scheduler` | the `{name}-scheduler` Deployment | `{name}-scheduler` | Picks a backend for every volume request the API accepts |
| `cinder-volume` | one `{name}-volume-{backend}` Deployment per projected `CinderBackend` | `{name}@{backend}` | Creates and serves the volumes of its one backend |
| `cinder-backup` | the `{name}-backup` Deployment, only while the single attached `CinderBackupBackend` is projected | `{name}-backup` | Writes and restores volume backups |

A volume backend's identity is what the volumes it holds are keyed by, so it is
derived from the CR and never from a pod: a Deployment roll, a rescheduled pod
and a replaced node all keep it. Rendered non-API processes serve no HTTP port.
Their readiness probe is `cinder-amqp-ready`, which reports whether a process
in the container holds a socket established to the broker port (see
[Container Images](../ci-cd/container-images.md#cinder)).

The figure shows the four process types and what each mounts. A `cinder-volume`
holds the export of its one backend, and the backup pod holds every volume
export beside its own target.

![The Cinder process types and their NFS mounts. A Cinder resource can run four process types: the API {cinder} on port 8776, the scheduler {cinder}-scheduler, one cinder-volume Deployment {cinder}-volume-{backend} per projected CinderBackend, and the optional backup Deployment {cinder}-backup while a CinderBackupBackend is projected. Each rendered workload uses RabbitMQ and MariaDB: the API hands a volume request to the scheduler over the bus, the scheduler hands it to a cinder-volume, and backup jobs travel the same way. Each cinder-volume mounts its own backend's NFS export at /var/lib/cinder/mnt/{md5}, where {md5} is the MD5 of server:path. The backup pod mounts every NFS volume export at that same path and its NFS backup target at /var/lib/cinder/backup_mount/{md5}. Every NFS export in a Cinder pod is an inline CSI volume of the driver nfs.csi.k8s.io. On a hypervisor node, nova-compute mounts the export itself when a volume attaches, at /var/lib/nova/mnt/{md5}, and mount propagation carries that mount to QEMU on the host. Locks are files inside each pod, and Memcached holds only the token cache.](../../diagrams/service-cinder-nfs-mounts.svg)

## Design decisions

The decision record lives in meta issue
[#979](https://github.com/C5C3/cobaltcore/issues/979). These are the entries
this operator implements, together with the choices the CRD carries.

- The message bus is required. `spec.messaging` has no optional form: the API
  hands every volume request to the scheduler over the bus, the scheduler hands
  it to a `cinder-volume`, and backup jobs travel the same way. Every rendered
  process and every migration Job receives the URL as the
  `OS_DEFAULT__TRANSPORT_URL` environment override sourced from the derived
  `{name}-transport-url` Secret, so the broker password stays out of the
  rendered configuration. Volume lifecycle notifications are dropped at the
  source
  (`[oslo_messaging_notifications] driver = noop`), because nothing in this
  deployment consumes them.
- No default backend. A volume type selects its backend by name, so the
  backends a `Cinder` serves are peers, and an empty set is a valid state rather
  than a violated invariant: `BackendsReady` is then True under the reason
  `NoBackends`. That is the one place the satellite shape departs from
  `GlanceBackend`, which elects exactly one default store.
- One immutable Secret per backend. Each projected backend has its own
  content-hashed `{name}-backend-{backend}-<hash>` Secret, with an NFS
  `shares` file or RBD Ceph configuration and keyring alongside `backend.conf`
  and `volume.conf`. Its `cinder-volume` Deployment
  consumes that configuration; when the backup service is rendered, its pod
  also mounts each projected RBD backend's keyring to read source volumes.
  Attaching a second backend leaves the first one's pods untouched.
- Inline CSI volumes for every share. A backend's export is mounted through an
  inline `nfs.csi.k8s.io` volume at `/var/lib/cinder/mnt/<md5 of server:path>`,
  the path os-brick's remotefs driver derives and cinder resolves every volume's
  provider location to. No PersistentVolume is bound and no cluster-scoped RBAC
  is needed, and a detaching backend leaves nothing to reclaim. The kind stack
  must enable the driver's inline mode; [#988](https://github.com/C5C3/cobaltcore/issues/988)
  tracks the required CI configuration.
- Detaching a backend runs a Job. A deleted `CinderBackend` is held by the
  `cinder.openstack.c5c3.io/service-remove` finalizer until its volume service
  is stopped and a `{name}-{backend}-service-remove` Job has run
  `cinder-manage service remove cinder-volume {name}@{backend}` against the
  database. Exit code 2 ("host not found") counts as success: a backend whose
  `cinder-volume` never registered has no row to remove and must still detach.
- The privsep posture is unprivileged (decision D3). Both privsep contexts,
  `[cinder_sys_admin]` and `[privsep_osbrick]`, are rendered with an empty
  `capabilities` value, because the pod's security context grants none, and
  `nas_secure_file_operations = true` is written explicitly so the driver runs
  its file operations as the service user instead of through a root helper the
  image has no sudoers entry for.
- Configuration reaches the processes as directories. Every process is launched
  with `--config-dir /etc/cinder/cinder.conf.d`, which holds a file named
  `cinder.conf`, plus the directories that carry its own overlay: the scheduler
  reads `scheduler.conf.d`, a volume service reads `backends.conf.d` and
  `volume.conf.d`, the backup service reads `backup.conf.d`. oslo.config reads
  every file in a directory, so the split is what keeps one process from
  registering under another's identity.
- A release bump rolls the applicable Deployments in pipeline order: scheduler,
  projected volume services, projected backup service, then API. After the
  contract phase, each rendered non-API Deployment rolls once more because the
  `cinder.c5c3.io/installed-release` pod annotation changes with
  `status.installedRelease`. Each process caches the RPC version its peers
  announced at startup, and that cache pins the wire format for the life of the
  process.

## Owned resources

The figure under
[Owned Resources](../keystone/keystone-reconciler.md#owned-resources) of the
Keystone operator draws the baseline this list follows: serving objects, config
and Secrets, Jobs and CronJobs.

For a `Cinder` named `{name}`, with `{backend}` and `{backupBackend}` the names
of the attached satellites:

| Resource | Name | Purpose |
| --- | --- | --- |
| Deployment | `{name}` | The API pods, uWSGI on port 8776 |
| Service | `{name}` | ClusterIP in front of the API pods on port 8776 |
| PodDisruptionBudget | `{name}` | The budget [`spec.podDisruptionBudget`](../keystone/keystone-crd.md#poddisruptionbudgetspec) sets; unset, `minAvailable: 1` above a lower replica bound of one, `maxUnavailable: 1` at one (the bound is the HPA's `minReplicas` while `spec.autoscaling` is set); selects the API component and excludes Job pods |
| HorizontalPodAutoscaler | `{name}` | Only while `spec.autoscaling` is set; the API is the only autoscaled Deployment |
| NetworkPolicy | `{name}` | Only while `spec.networkPolicy` is set; one policy covers every workload and the Job pods |
| HTTPRoute | `{name}` | Only while `spec.gateway` is set |
| Deployment | `{name}-scheduler` | `cinder-scheduler` |
| Deployment | `{name}-volume-{backend}` | The `cinder-volume` of one projected backend |
| Deployment | `{name}-backup` | `cinder-backup`, only while a backup backend is projected |
| ConfigMap | `{name}-config-<hash>` | Immutable, content-addressed `cinder.conf` and `scheduler.conf`, plus `logging.ini` and `policy.yaml` when applicable; 3 historical retained |
| Secret | `{name}-backend-{backend}-<hash>` | Immutable, content-addressed backend and volume configuration; NFS adds a `shares` file, while RBD adds Ceph configuration and a keyring; 3 historical retained |
| Secret | `{name}-backup-{backupBackend}-<hash>` | Immutable, content-addressed `backup.conf`; RBD targets also carry Ceph configuration and a keyring; 3 historical retained |
| Secret | `{name}-db-connection` | The derived pymysql DSN, consumed through `OS_DATABASE__CONNECTION` |
| Secret | `{name}-transport-url` | The derived `rabbit://` URL, consumed through `OS_DEFAULT__TRANSPORT_URL` |
| Job | `{name}-db-sync` | `cinder-manage db sync` |
| Job | `{name}-db-expand`, `{name}-db-migrate`, `{name}-db-contract` | The three release-upgrade phases |
| CronJob | `{name}-db-purge` | The recurring `cinder-manage db purge` |
| Job | `{name}-{backend}-service-remove` | Unregisters one detaching backend's volume service |
| MariaDB `Database` / `User` / `Grant` | `{name}` | Managed mode only (`spec.database.clusterRef`); a brownfield database is left alone |

## Reference pages

- [Cinder CRD](./cinder-crd.md): the `spec`/`status` contract, the rendered
  defaults, and the validation rules
- [CinderBackend CRD](./cinder-backend-crd.md): one volume backend, its
  conditions, and the detach contract
- [CinderBackupBackend CRD](./cinder-backup-backend-crd.md): the single backup
  driver and its conditions
- [Controller Events](./cinder-events.md): the Kubernetes events the three
  controllers emit
- [Reconciler Architecture](./cinder-reconciler.md): the sub-reconciler
  pipeline, conditions, and requeue semantics
- [Upgrade Flow](./cinder-upgrade-flow.md): the four phases of a release
  upgrade, the pre-flight checks, the roll order, and the abort recipe
