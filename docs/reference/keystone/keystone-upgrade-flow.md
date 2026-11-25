---
title: Keystone Upgrade Flow
quadrant: operator
---

# Keystone Upgrade Flow

Reference documentation for the Keystone expand-migrate-contract database upgrade
flow. The operator automatically performs phased database migrations when
`spec.image.tag` changes to a new OpenStack release, maintaining API availability
throughout the upgrade.

For CRD type definitions (including upgrade status fields), see
[Keystone CRD API Reference](./keystone-crd.md). For the reconciler architecture
and sub-reconciler contracts, see
[Keystone Reconciler Architecture](./keystone-reconciler.md).

---

## Overview

OpenStack services use the expand-migrate-contract pattern to perform zero-downtime
database schema upgrades across releases. The three phases allow old and new code to
coexist during the transition:

1. **Expand** -- Add new columns, tables, and triggers so the old code can still
   read/write while new schema elements are populated.
2. **Migrate** -- Copy or transform data from old schema elements to new ones.
3. **Contract** -- Remove old columns, tables, and triggers that are no longer needed.

The Keystone operator implements this as a state machine within the `reconcileDatabase`
sub-reconciler, coordinated with `reconcileDeployment` for the rolling update phase
between migrate and contract. The phase machine itself lives in
`internal/common/database` and is shared with the Glance, Cinder, Nova and
Neutron operators; Keystone supplies the image-tag seam and the `keystone-manage` phase commands.

---

## Version Format

OpenStack releases follow a `YYYY.N` naming convention, with two releases per year:

| Component | Format | Examples |
| --- | --- | --- |
| Base release | `YYYY.N` where N is 1 or 2 | `2026.1`, `2026.2`, `2027.1` |
| Patch release | `YYYY.N-suffix` | `2026.1-p1`, `2026.1-hotfix` |

The operator parses version strings using `ParseRelease()` in
`internal/common/release/release.go`. Parsing rules:

- The base part must be exactly two dot-separated integers (`YYYY.N`).
- Year must be >= 2010.
- Minor version must be exactly 1 or 2.
- An optional suffix after `-` is treated as a patch identifier and stripped for
  upgrade comparison.
- The Keystone CRD accepts OCI-formatted tags, including tags the release parser
  does not recognize. The webhook checks the release floor only when a tag
  parses as a release.
- `VersionParseError` occurs when an active release transition compares two
  non-empty, different tags and either tag cannot be parsed. An empty tag
  disables release tracking; a digest-only image does not enter the upgrade
  flow.

A non-release tag such as `latest` can therefore pass admission. On a fresh
Keystone, the simple `db_sync` path records any non-empty tag as
`status.installedRelease`; a later tag change then fails with
`VersionParseError`. Use a `YYYY.N` tag, optionally with a suffix, to keep
release tracking usable.

### Valid Upgrade Paths

Only **sequential** upgrades are supported. A sequential upgrade is exactly one
release step forward:

| From | To | Valid | Reason |
| --- | --- | --- | --- |
| `2026.1` | `2026.2` | Yes | Same year, minor +1 |
| `2026.2` | `2027.1` | Yes | Year +1, from minor 2 to minor 1 |
| `2026.1` | `2027.1` | **No** | Skip-level (skips 2026.2) |
| `2026.2` | `2026.1` | **No** | Downgrade |

The Keystone validating webhook admits every tag in this table when it meets
the release floor. The operator refuses invalid paths in its Database step,
before it touches the Deployment. A
downgrade sets `DatabaseReady=False` with reason `DowngradeNotSupported` and
emits a `DowngradeNotSupported` Warning event on the Keystone CR.
`status.installedRelease` and the image the Deployment runs stay as they were.
Like the webhooks of the other service operators, the Keystone webhook has no
downgrade rule of its own. A change to an older tag at or above the release
floor is therefore admitted, and the refusal shows only in the status and the
event. A Keystone that a
ControlPlane manages is stopped earlier when its release moves: the ControlPlane
webhook rejects a lower `spec.openStackRelease` at admission (see
[Update-only immutability rules](../c5c3/controlplane-crd.md#update-only-immutability-rules)).
A `spec.services.keystone.image` override is projected as written, so an older
override tag meets the operator's refusal instead.

### Patch Revisions

Tag changes that differ only in patch suffix (e.g., `2026.1` to `2026.1-p1`)
are not treated as phased upgrades. They use the simple `db_sync` path. The
operator does not verify that a patch image is schema-compatible with that
path, so use patch builds whose migrations are safe to run without the
expand-migrate-contract sequence.

---

## Status Fields

Four status fields track the upgrade lifecycle. All are updated atomically via the
status subresource.

| Field | Type | During Upgrade | Outside Upgrade |
| --- | --- | --- | --- |
| `status.installedRelease` | `string` | The release version **before** the upgrade began | The currently deployed release version |
| `status.installedImage` | `string` | The `spec.image` reference that migrated the installed schema | The `spec.image` reference whose `db_sync` last completed |
| `status.targetRelease` | `string` | The release version being upgraded **to** | Empty (`""`) |
| `status.upgradePhase` | `UpgradePhase` | Current phase (see below) | Empty (`""`) |

### installedRelease

Set after the first successful `db_sync` Job completion. For fresh deployments
(no prior `installedRelease`), the value is initialized to `spec.image.tag` after
`db_sync` completes. An image without a tag leaves it untouched, because a digest
alone names no release. This field is visible as the `Release` printer column in
`kubectl get keystones` output.

### installedImage

Set to `spec.image.Reference()` (`repository:tag`, or `repository@digest` when a
digest is pinned) after every `db_sync` and schema check that completed, and in
the pass in which the contract Job completes an upgrade. A running or failed Job
leaves it alone, and so does an aborted upgrade. A Keystone created before the
field existed gets it on its first such pass, without a Job re-running. The
field feeds the unchanged-image check of
[Pinning the Image by Digest](#pinning-the-image-by-digest) and the digest
check of [Aborting an Upgrade](#aborting-an-upgrade); while it is empty,
neither check applies.

### targetRelease

Set to `spec.image.tag` when an upgrade is initiated. Cleared (set to `""`) when
the upgrade completes successfully or is aborted. During an active upgrade,
reverting `spec.image.tag` to `installedRelease` aborts the upgrade (see
[Aborting an Upgrade](#aborting-an-upgrade)); changing it to any other value that
differs from `targetRelease` blocks with an `UpgradeTargetChanged` condition.

### upgradePhase

An enum with four valid values during an upgrade:

| Value | Description |
| --- | --- |
| `Expanding` | Running `db_sync --expand` with the NEW image |
| `Migrating` | Running `db_sync --migrate` with the NEW image |
| `RollingUpdate` | Waiting for the Deployment to roll out with the NEW image |
| `Contracting` | Running `db_sync --contract` with the NEW image |

---

## Phase Transitions

The upgrade proceeds through a fixed sequence of phases. A phase ends when its
Job completes, and `RollingUpdate` ends when the Deployment has finished rolling
out.

The figure draws the four phases with the gate in front of them, the state each
failure leaves, and the two ways out of an upgrade in flight.
[Phase Details](#phase-details) has the command of each phase.

![The release upgrade as a state machine, in two panels. Phased upgrade, which Keystone, Glance, Cinder, Nova and Neutron share: a spec release one release ahead of installedRelease starts Expanding, and a release that does not parse, is older or skips a release is rejected with VersionParseError, DowngradeNotSupported or UpgradePathInvalid while the old image keeps running. The Database step moves the upgrade from Expanding to Migrating and on to RollingUpdate as each phase Job completes, the Deployment step moves it to Contracting once every replica runs the new image, and the Database step ends it when the contract Job completes and installedRelease becomes the target. A phase Job that used up its retries holds its phase as ExpandFailed, MigrateFailed or ContractFailed. A spec that changes to a third release holds the upgrade as UpgradeTargetChanged until it names the target again. Setting the spec back to installedRelease aborts from every phase: that is safe during Expanding, Migrating and RollingUpdate and unsafe during Contracting, where the old release would meet a contracted schema. Single pass, which Barbican and Placement run: one db-sync Job on the new image, the same rejections plus ImageReleaseMismatch, the failure state DBSyncFailed, no phases and no abort.](../../diagrams/service-upgrade-phases.svg)

### Phase Details

#### Expanding

- **Job name:** `{name}-db-expand`
- **Image:** NEW release, `repository:<spec.image.tag>`, or `repository@<spec.image.digest>`
  when a digest is pinned. Expand migrations are owned by the target release's
  alembic tree; running them with the old binary would leave the contract step
  ahead of expand (`_validate_upgrade_order` fails).
- **Command:** `keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ db_sync --expand`
- **On completion:** Phase transitions to `Migrating`, requeues after `RequeueNextPass` (1s).
- **On failure:** `DatabaseReady=False` with reason `ExpandFailed`.

#### Migrating

- **Job name:** `{name}-db-migrate`
- **Image:** NEW release, the same reference as Expanding, for the same reason.
- **Command:** `keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ db_sync --migrate`
- **On completion:** Phase transitions to `RollingUpdate`, requeues after `RequeueNextPass` (1s).
- **On failure:** `DatabaseReady=False` with reason `MigrateFailed`.

#### RollingUpdate

- **No Job created.** The `reconcileDatabase` sub-reconciler returns `ctrl.Result{}`
  (empty result), allowing the reconciler chain to continue to `reconcileDeployment`.
- `reconcileDeployment` ensures the Deployment runs `spec.image` (the NEW image).
  Kubernetes performs a rolling update of the pods.
- **On a finished rollout:** once every replica is updated, ready and counted,
  `reconcileDeployment` transitions the phase to `Contracting` and requeues.
- **Until then:** Requeues with `RequeueDeploymentPolling` (10s).
- The Keystone API remains available throughout because old pods continue serving
  traffic until new pods pass readiness checks.

#### Contracting

- **Job name:** `{name}-db-contract`
- **Image:** NEW release, the same reference as Expanding
- **Command:** `keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ db_sync --contract`
- **On completion:** Upgrade finalized (see below).
- **On failure:** `DatabaseReady=False` with reason `ContractFailed`.

#### Upgrade Completion

When the contract Job completes successfully:

1. `status.installedRelease` is updated to `status.targetRelease` (the new version),
   and `status.installedImage` to the reference the phase Jobs ran.
2. `status.targetRelease` is cleared.
3. `status.upgradePhase` is cleared.
4. `DatabaseReady` condition is set to `True` with reason `DatabaseSynced`.

---

## Condition Reasons

The `DatabaseReady` condition reflects upgrade state with specific reasons:

### Progress Reasons

| Reason | Phase | Description |
| --- | --- | --- |
| `ExpandInProgress` | Expanding | Expand Job is running or phase was just initiated |
| `MigrateInProgress` | Migrating | Migrate Job is running or expand just completed |
| `UpgradeRollingUpdate` | RollingUpdate | Waiting for Deployment rollout to complete |
| `ContractInProgress` | Contracting | Contract Job is running |

### Failure Reasons

| Reason | Phase | Description |
| --- | --- | --- |
| `ExpandFailed` | Expanding | Expand Job failed permanently (exceeded backoff limit) |
| `MigrateFailed` | Migrating | Migrate Job failed permanently |
| `ContractFailed` | Contracting | Contract Job failed permanently |

### Validation Reasons

| Reason | Phase | Description |
| --- | --- | --- |
| `VersionParseError` | Pre-upgrade | A non-empty installed or target tag cannot be parsed as `YYYY.N` with an optional suffix |
| `DowngradeNotSupported` | Pre-upgrade | The target release is older than `installedRelease` |
| `UpgradePathInvalid` | Pre-upgrade | Upgrade is not sequential (e.g., skip-level) |
| `ImageReleaseMismatch` | Pre-upgrade | `spec.image.tag` moves one release ahead of `installedRelease` while `spec.image` still names the build of `installedImage`, the image that migrated the installed schema (see [Pinning the Image by Digest](#pinning-the-image-by-digest)) |
| `ImageReleaseMismatch` | Any active phase | `spec.image.tag` was reverted to `installedRelease` to abort, but a pinned `spec.image.digest` still names another build than `installedImage` (see [Aborting an Upgrade](#aborting-an-upgrade)) |
| `UpgradeTargetChanged` | Any active phase | `spec.image.tag` was changed during an active upgrade to a value that is neither `targetRelease` nor `installedRelease` |

Upgrade progress messages include the source and target release strings, for
example `"Expand phase running: 2026.1 -> 2026.2"`. A `VersionParseError`
message identifies the release string that failed to parse.

---

## Data Flow

The upgrade logic is distributed across two sub-reconcilers that execute sequentially
in the main reconcile loop:

![How the two sub-reconcilers of the Keystone operator share a release upgrade. reconcileDatabase, called first in the reconciler chain, checks for an active upgrade, where upgradePhase is set: a tag reverted to installedRelease aborts, deleting the phase Jobs, clearing the state and requeuing; a tag changed to another value blocks with UpgradeTargetChanged; otherwise reconcileUpgrade dispatches by phase. It then asks isUpgrade(), true when installedRelease is set, the tag differs and the upgrade is not patch-only: no runs a simple db_sync that sets installedRelease to the tag on completion, yes runs initiateUpgrade, which validates the path, sets targetRelease and Expanding and requeues. Only a zero-value result continues the pass to reconcileDeployment, which ensures the Deployment at spec.image.tag; when upgradePhase is RollingUpdate and the Deployment has fully rolled out it sets upgradePhase to Contracting and requeues back to reconcileDatabase, otherwise it sets DeploymentReady and Endpoint.](../../diagrams/service-keystone-upgrade-dispatch.svg)

The sequential sub-reconciler pattern (return early on non-zero result) naturally
prevents `reconcileDeployment` from running during expand, migrate, and contract
phases. Only the `RollingUpdate` phase passes through to `reconcileDeployment`.

---

## Job Details

Each upgrade phase creates a distinctly named Job to avoid interference with the
existing `db_sync` Job and to provide a clear audit trail.

| Phase | Job Name | Image | db_sync Flag |
| --- | --- | --- | --- |
| Expanding | `{name}-db-expand` | `repository:<spec.image.tag>` (NEW), or `repository@<spec.image.digest>` when pinned | `--expand` |
| Migrating | `{name}-db-migrate` | `repository:<spec.image.tag>` (NEW), or `repository@<spec.image.digest>` when pinned | `--migrate` |
| Contracting | `{name}-db-contract` | `repository:<spec.image.tag>` (NEW), or `repository@<spec.image.digest>` when pinned | `--contract` |

All upgrade Jobs share these properties:

- **Backoff limit:** 4 retries before permanent failure.
- **Restart policy:** `Never` (failed pods are not restarted).
- **Security context:** PSS Restricted profile via `restrictedSecurityContext()`.
- **Config mount:** Keystone configuration ConfigMap at `/etc/keystone/keystone.conf.d/`.
- **Idempotency:** `RunJob` checks for existing Jobs before creating new ones. If a
  completed Job exists with a matching pod template spec, it is reused. If the spec
  changed (e.g., operator upgrade), the old Job is deleted and a new one is created.

---

## Fresh Deployments

When `status.installedRelease` is empty (first deployment), the operator uses the
existing simple `db_sync` path:

1. A single `{name}-db-sync` Job runs the `scripts/db_sync_reset.py` pre-step,
   then `keystone-manage db_sync` (no phase flags).
2. On successful completion, `status.installedRelease` is set to `spec.image.tag`.
3. No expand, migrate, or contract Jobs are created.

This avoids adding unnecessary upgrade overhead to new installations.

---

## Interrupted Upgrades

The upgrade state machine is resilient to operator restarts and API server timeouts
because all state is persisted in the Keystone CR status:

- `status.upgradePhase` persists across reconcile cycles and operator pod restarts.
- On restart, the reconciler reads the current phase and resumes from that point.
- Completed Jobs are detected via their existing status. The operator does not
  re-run a phase whose Job has already completed.
- `RunJob` idempotency prevents duplicate Jobs from being created if the operator
  restarts while a Job is still running.

### Resume Behavior by Phase

| Scenario | Behavior |
| --- | --- |
| Operator restarts during Expanding, expand Job still running | Reconciler polls the existing Job, requeues until complete |
| Operator restarts after expand Job completed | Reconciler detects completion, transitions to Migrating |
| Operator restarts during RollingUpdate | Reconciler checks Deployment readiness, transitions to Contracting when ready |
| Operator restarts during Contracting, contract Job completed | Reconciler detects completion, finalizes upgrade |

---

## Aborting an Upgrade

A sequential upgrade can be aborted before it completes by reverting
`spec.image.tag` to the value in `status.installedRelease`. Use this when an
upgrade is blocked, for example when an expand or migrate Job fails
permanently (exceeds its backoff limit) or its Pod cannot pull the target image.

When the operator observes `spec.image.tag == status.installedRelease` while an
upgrade is active (`status.upgradePhase` is set), it:

1. Deletes the `<cr-name>-db-expand`, `<cr-name>-db-migrate`, and
   `<cr-name>-db-contract` Jobs (with background propagation, so their Pods are
   removed too).
2. Clears `status.upgradePhase` and `status.targetRelease`.
3. Emits an `UpgradeAborted` event on the Keystone CR.
4. Requeues, so the next reconcile takes the steady-state `db_sync` path and
   restores `DatabaseReady` against the installed release.

With a digest pinned beside the tag, the same edit also reverts
`spec.image.digest` to the build `status.installedImage` records. The
steady-state `db_sync` after the abort runs `spec.image`, so on the target build
it would apply the target release's expand and contract migrations in one Job.
The operator refuses such an abort with `DatabaseReady=False`, reason
`ImageReleaseMismatch`, and keeps the upgrade state and the phase Jobs until the
digest is reverted too. When `status.installedImage` names a tag, no digest
matches it, and the refusal names two edits. Removing the digest in the same
patch as the tag leaves the `db_sync` after the abort and the Deployment on the
mutable tag. To keep the pin, patch `status.installedImage` to
`<repository>@<digest of the installed build>` and set `spec.image.digest` to
that digest.

```bash
# Abort an in-flight upgrade by reverting the tag to the installed release.
# Digest-pinned image: revert "digest" in the same patch. A tag reverted alone
# beside the target digest is refused with ImageReleaseMismatch.
kubectl patch keystone <name> --type=merge \
  -p '{"spec":{"image":{"tag":"<installed-release>"}}}'

# Image with tag and digest: revert both to the build status.installedImage names.
kubectl patch keystone <name> --type=merge \
  -p '{"spec":{"image":{"tag":"<installed-release>","digest":"<installed-digest>"}}}'

# status.installedImage names a tag: to keep the pin, also record the installed
# build's digest there. The order of this patch and the one above is free.
kubectl patch keystone <name> --subresource=status --type=merge \
  -p '{"status":{"installedImage":"<repository>@<installed-digest>"}}'
```

::: warning Abort is only safe before the contract phase
Expand and migrate are **additive** by design: they add the new columns and
tables and backfill data without dropping anything the installed release still
reads, so the pre-contract schema is a superset both releases run against.
Aborting during **Expanding**, **Migrating**, or **RollingUpdate** is therefore
safe. The **contract** phase drops the columns the new release no longer needs;
aborting during **Contracting** can leave the installed release pointed at a
schema missing fields it expects. The operator clears the upgrade state from any
active phase, so validate the database before relying on a Contracting-phase
abort. Once contract completes, the upgrade is finished and reverting the tag is
a downgrade, which the operator rejects.
:::

---

## Pinning the Image by Digest

`spec.image` takes one of three forms. The form decides what the pods and Jobs
run and whether the release machine sees a release:

| Form | The pods and Jobs run | Release tracking |
| --- | --- | --- |
| `tag` only | `repository:tag` | On: the tag names the release |
| `digest` only | `repository@digest` | Off: `installedRelease` is left untouched and no upgrade is detected |
| `tag` and `digest` | `repository@digest` | On: the tag names the release |

The operator never rolls a pod when a mutable tag moves, so a deployment that
follows a moving release tag pins the digest. With the tag beside the digest,
that Keystone keeps its release detection. A release change runs the expand,
migrate and contract phases, `status.installedRelease` reports the release, and
admission checks the tag against the release floor and the `extraConfig` option
catalog. No operator checks that the digest is a build of the release the tag
names.

### Upgrading a Digest-Pinned Keystone

Move `tag` and `digest` to the next release in one patch:

```bash
kubectl patch keystone <name> --type=merge \
  -p '{"spec":{"image":{"tag":"2026.2","digest":"sha256:<2026.2 build>"}}}'
```

The expand, migrate and contract Jobs and the Deployment run
`repository@<new digest>`. When the contract Job completes,
`status.installedRelease` becomes `2026.2` and `status.installedImage` the new
reference. A digest change under the target tag during an active upgrade is
admitted: the Job of the current phase is re-created on the new reference, as it
is for a re-pushed tag.

### Unchanged-Image Refusal

A release bump of `spec.image.tag` that leaves `spec.image` on the build
`status.installedImage` records is refused. With a digest on both sides only the
digests are compared, so moving `spec.image.repository` to a mirror of the same
build is no change. With a digest pinned, the phase Jobs would run the installed
build, migrate nothing, and still mark the new release installed. The operator
sets `DatabaseReady=False` with reason `ImageReleaseMismatch`, records a Warning
event of the same reason, and returns the error. The condition and the event
carry the same message:

```text
upgrade from 2026.1 to 2026.2 leaves spec.image unchanged (ghcr.io/c5c3/keystone@sha256:<digest>), so the phase Jobs would run the installed build: either bump spec.image.digest in lockstep with spec.image.tag, or, if that image already migrated the schema because its digest was bumped before spec.image.tag was, patch status.installedRelease to 2026.2 to record the migration that has already run
```

The refusal sets no `upgradePhase` and no `targetRelease`, creates no Job and
leaves the Deployment alone, so the next reconcile repeats it. It ends when the
digest changes, when the tag returns to `status.installedRelease`, or when
`status.installedRelease` is patched. The check applies to a sequential bump
only: a downgrade, a skipped release and a release that does not parse keep
`DowngradeNotSupported`, `UpgradePathInvalid` and `VersionParseError`. An empty
`status.installedImage` skips it.

Do not move `spec.image.digest` to a build of another release without moving
`spec.image.tag` in the same edit. The operator cannot tell such a digest from a
rebuild of the installed release, so it takes the steady-state path. The plain
`db_sync` Job runs before the Deployment rolls and applies the new release's
expand and contract migrations in one run while the old-release pods still
serve, and the new image is recorded under the old release. The tag bump that
follows is refused, because the image no longer changes. Once this has
happened, the migration has run, so record it:

```bash
kubectl patch keystone <name> --subresource=status --type=merge \
  -p '{"status":{"installedRelease":"<release>"}}'
```

### What Each Edit Does

| Edit of a Ready Keystone | Result |
| --- | --- |
| `tag` and `digest` both move to the next release | The expand, migrate and contract Jobs run `repository@<new digest>`; `installedRelease` and `installedImage` move |
| `digest` moves to a rebuild of the same release, `tag` keeps its release | `db_sync` re-runs and the Deployment rolls; no phases |
| `tag` moves to the next release, `digest` stays | Refused with `ImageReleaseMismatch` |
| `digest` moves to the next release first, `tag` follows | Not supported. The first edit runs the next release's plain `db_sync`, contract migrations included, while the old-release pods serve, and records it under the old release; the second is refused with the advice to patch `status.installedRelease` |
| A tag-only image gains the digest of its release | The reference changes from `repository:tag` to `repository@digest`: `db_sync` re-runs and the Deployment rolls once; no phases |
| A digest-only image with an empty `installedRelease` gains a tag | The next sync pass sets `installedRelease` to the tag. The reference is unchanged, so no Job re-runs for a tag below `2026.2`. From `2026.2` on the rendered configuration drops `[oslo_policy] enforce_scope`, so `db_sync` re-runs and the Deployment rolls once |
| A digest-only image with a stale `installedRelease` gains the tag of the release it runs | One release ahead: refused with `ImageReleaseMismatch`. Any other distance: `UpgradePathInvalid` or `DowngradeNotSupported`. Patching `status.installedRelease` ends both |
| An image with both fields loses the tag | Release tracking stops and `installedRelease` keeps its value. A tag of `2026.2` or later took `[oslo_policy] enforce_scope` out of the configuration, so dropping it re-renders the configuration once. During an active upgrade the target-changed guard reports `UpgradeTargetChanged` |

---

## Default-on Trust Flush at Upgrade Time

Starting with the release that ships default-on trust flush, the defaulting
webhook adds `spec.trustFlush` whenever the field is omitted, so every Keystone
CR ends up running `keystone-manage trust_flush` hourly by default. This
applies to both fresh deployments and brownfield CRs whose original manifests
never set the field. For the CRD-level shape and `suspend: true` opt-out, see
[`TrustFlushSpec`](./keystone-crd.md#trustflushspec).

### Defaulting on the Next Admission Round-trip

The webhook does not update stored objects in etcd when the operator upgrade
completes. Kubernetes admission webhooks only run on `CREATE` and `UPDATE`
requests. An existing brownfield CR that lacks
`spec.trustFlush` retains that shape in etcd until something writes the
object. The trust-flush CronJob is created after the next admission round-trip, which
can happen via either of:

- A fresh `kubectl apply -f` (or GitOps reconciliation) of the CR manifest.
- A `kubectl edit` or `kubectl patch` on the same object.

> **Note:** Status subresource writes (which the controller does on its own)
> bypass the defaulting webhook, so reconciliation alone will not add the
> field. Use one of the spec writes above, or see "Triggering Admission
> Defaulting" below.

### CronJob Creation Timeline

| Time | Cluster State |
| --- | --- |
| `t0` | New operator (with the default-on trust-flush webhook) is installed and Ready. Existing brownfield CR with no `spec.trustFlush` is unchanged in etcd. No `{name}-trust-flush` CronJob exists. |
| `t1` | A spec write occurs (apply / edit / patch). The webhook adds `spec.trustFlush = {schedule: "0 * * * *", suspend: false}`; the persisted CR now carries the field. |
| `t1+ε` | The reconciler observes the updated CR and calls `job.EnsureCronJob` on the trust-flush spec. The `{name}-trust-flush` CronJob appears and `TrustFlushReady=True/TrustFlushReady` is set. |
| First `:00` minute after `t1+ε` | The Kubernetes CronJob controller creates the first Job pod, which runs `keystone-manage trust_flush` against the database. |

### Triggering Admission Defaulting

If you want to add the field immediately after an operator upgrade
without waiting for the next GitOps sync, trigger an empty patch through the
defaulting webhook:

```bash
kubectl patch keystone <name> --type=merge -p '{}'
```

The webhook still runs on this admission round-trip and adds
`spec.trustFlush`. The reconciler then ensures the CronJob.

### Pre-upgrade Recommendation for Large Trust Tables

The first `trust_flush` execution on a cluster that has never run the command
walks the full `trust` table, deleting expired delegations in a single
transaction. On clusters with very large trust tables (hundreds of thousands
of expired rows or more), this first run can hold MariaDB locks long enough
to disturb concurrent Keystone API workloads.

To smooth the transition, either:

1. **Pre-flush before upgrade.** Run a one-shot trust flush against the old
   release with a recent `--date` so the bulk of the historical purge happens
   in a controlled maintenance window:

   ```bash
   # Replace 2026-11-21T00:00:00Z with a date 7 days before today (UTC, ISO 8601).
   # The literal date is used here instead of $(date -u -d '7 days ago' +%FT%TZ)
   # because GNU `date -d` is not available on macOS/BSD shells.
   kubectl exec -n openstack deploy/<name> -- \
     keystone-manage trust_flush --date 2026-11-21T00:00:00Z
   ```

2. **Stagger the rollout.** Roll the operator upgrade out one Keystone CR at a
   time on multi-CR clusters, and pause between CRs to confirm the first
   `{name}-trust-flush` Job pod completes within the SLO before continuing.
   Each CR's first run happens independently. Staggering caps the concurrent
   database load.

After the first successful run, subsequent hourly runs only delete rows whose
`expires_at` fell within the previous hour, and lock pressure returns to
steady-state levels.

### Opting Out per CR

To keep an individual CR off the hourly cadence after upgrade, for example
because that environment never issues trusts, set `spec.trustFlush.suspend:
true`. The CronJob
resource is preserved with `spec.suspend: true` and can be unsuspended later
without a delete/recreate. Removing the field is not effective on a
webhook-enabled cluster: the next admission round-trip adds the
hourly schedule.

---

## Troubleshooting

### Checking Upgrade Status

View the current upgrade state:

```bash
kubectl get keystone <name> -o jsonpath='{.status.installedRelease}'
kubectl get keystone <name> -o jsonpath='{.status.targetRelease}'
kubectl get keystone <name> -o jsonpath='{.status.upgradePhase}'
```

Or inspect all three fields together:

```bash
kubectl get keystone <name> -o jsonpath='{
  "installed": "{.status.installedRelease}",
  "target": "{.status.targetRelease}",
  "phase": "{.status.upgradePhase}"
}'
```

The `Release` printer column shows `installedRelease` in standard `kubectl get`
output:

```bash
kubectl get keystones
# NAME       READY   ENDPOINT                                            RELEASE   SUSPENDED   AGE
# keystone   True    http://keystone.openstack.svc:5000/v3               2026.1                7d
```

### Inspecting Conditions

Check the `DatabaseReady` condition for upgrade-specific reasons:

```bash
kubectl get keystone <name> -o jsonpath='{.status.conditions[?(@.type=="DatabaseReady")]}'
```

During an active upgrade, this shows the current phase reason and a message with
version strings:

```json
{
  "type": "DatabaseReady",
  "status": "False",
  "reason": "MigrateInProgress",
  "message": "Migrate phase running: 2026.1 -> 2026.2",
  "observedGeneration": 3
}
```

### Inspecting Upgrade Jobs

List the upgrade Jobs:

```bash
kubectl get jobs -l app.kubernetes.io/managed-by=keystone-controller \
  --sort-by=.metadata.creationTimestamp
```

Or directly by name pattern:

```bash
kubectl get jobs <name>-db-expand <name>-db-migrate <name>-db-contract
```

Check Job logs for a specific phase:

```bash
kubectl logs job/<name>-db-expand
kubectl logs job/<name>-db-migrate
kubectl logs job/<name>-db-contract
```

### Common Issues

#### UpgradePathInvalid

**Symptom:** `DatabaseReady=False`, reason `UpgradePathInvalid`.

**Cause:** The operator detected a non-sequential upgrade (e.g., `2026.1` to
`2027.1`).

**Resolution:** Only sequential upgrades are supported. Upgrade through each
intermediate release in order:

```yaml
# Step 1: 2026.1 -> 2026.2
spec:
  image:
    tag: "2026.2"
# Wait for upgrade to complete, then:
# Step 2: 2026.2 -> 2027.1 (applies once 2027.1 is wired under releases/)
spec:
  image:
    tag: "2027.1"
```

#### ImageReleaseMismatch

**Symptom:** `DatabaseReady=False`, reason `ImageReleaseMismatch`, and a Warning
event of the same reason. On a refused release bump `upgradePhase` and
`targetRelease` stay empty; on a refused abort they keep the upgrade in flight.

**Cause:** `spec.image.tag` moved one release ahead of `status.installedRelease`,
but `spec.image` still names the build of `status.installedImage`: a digest
pinned beside the tag did not move with it. A message that starts with
`abort of upgrade` has the opposite cause: the tag was reverted to
`status.installedRelease` to abort, and the digest still names the target build.

**Resolution:** For a refused abort, revert `spec.image.digest` to the build
`status.installedImage` records in the same patch as the tag. When
`status.installedImage` names a tag, either remove the digest, which leaves the
Keystone on the mutable tag, or patch `status.installedImage` to the installed
build's digest and pin that digest (see
[Aborting an Upgrade](#aborting-an-upgrade)). For a refused release bump, choose
one of:

- Bump `spec.image.digest` to the build of the new release in the same edit as
  the tag (see [Upgrading a Digest-Pinned Keystone](#upgrading-a-digest-pinned-keystone)).
- If that digest already migrated the schema, because it was bumped before the
  tag, patch `status.installedRelease` to the new release:
  `kubectl patch keystone <name> --subresource=status --type=merge -p '{"status":{"installedRelease":"<release>"}}'`.
- Revert `spec.image.tag` to `status.installedRelease`.

#### VersionParseError

**Symptom:** `DatabaseReady=False`, reason `VersionParseError`.

**Cause:** During a release transition, either the non-empty
`status.installedRelease` or `spec.image.tag` cannot be parsed as `YYYY.N` with
an optional suffix (e.g., `latest`, `abc`, or `2025`).

**Resolution:** Use a valid OpenStack release tag in `spec.image.tag`. If
`installedRelease` is corrupted, manual status patching may be required (see
below).

#### UpgradeTargetChanged

**Symptom:** `DatabaseReady=False`, reason `UpgradeTargetChanged`.

**Cause:** `spec.image.tag` was changed during an active upgrade to a value
that is neither the current `targetRelease` nor `installedRelease`.

**Resolution:** Choose one of:

- Revert `spec.image.tag` to `status.targetRelease` to continue the current
  upgrade.
- Revert `spec.image.tag` to `status.installedRelease` to abort the upgrade and
  return to the installed release (see
  [Aborting an Upgrade](#aborting-an-upgrade)).
- Wait for the current upgrade to complete before changing the tag again.

The operator does not support retargeting an upgrade to a third release
mid-flight.

#### ExpandFailed / MigrateFailed / ContractFailed

**Symptom:** `DatabaseReady=False`, reason `ExpandFailed`, `MigrateFailed`, or
`ContractFailed`.

**Cause:** The `keystone-manage db_sync --{phase}` command failed. This typically
indicates a database schema incompatibility, missing database connectivity, or an
issue with the Keystone image.

**Resolution:**

1. Check Job logs: `kubectl logs job/<name>-db-{phase}`
2. Check Job events: `kubectl describe job/<name>-db-{phase}`
3. Verify database connectivity from within the namespace.
4. Verify the Keystone image supports the `db_sync --{phase}` flags.
5. After fixing the root cause, delete the failed Job to allow the operator to
   retry: `kubectl delete job/<name>-db-{phase}`

#### Manual Status Patching

In exceptional cases (corrupted status, testing), the status subresource can be
patched directly:

```bash
# Reset upgrade state (use with caution)
kubectl patch keystone <name> --type=merge --subresource=status \
  -p '{"status":{"upgradePhase":"","targetRelease":"","installedRelease":"2026.1"}}'
```

Manual status patching bypasses operator validation and can leave the database in
an inconsistent state. Only use this as a last resort when the operator cannot
recover automatically.

---

## Sub-Resource Rename

A previous change dropped the `-api` suffix from operator-managed sub-resources.
Clusters deployed before this change have sub-resources named `<cr-name>-api`; <!-- keystone-api-legacy: pre-rename name documented by the upgrade runbook. -->
clusters deployed after that change carry sub-resources named `<cr-name>` (bare CR
name). When the operator is upgraded across this boundary, the rename takes effect
on the next reconcile that touches each sub-resource.

### Affected Sub-Resources

The following sub-resources are renamed from `<cr-name>-api` to `<cr-name>`: <!-- keystone-api-legacy: pre-rename name documented by the upgrade runbook. -->

- `Deployment`
- `Service` (ClusterIP)
- `PodDisruptionBudget`
- `HorizontalPodAutoscaler` (when `spec.autoscaling` is set)
- `NetworkPolicy`
- `HTTPRoute` (when `spec.gateway` is set)
- Container name and named container port (`5000`) inside the Deployment Pod template

The cluster-internal Service DNS therefore changes from
`http://<cr-name>-api.<namespace>.svc.cluster.local:5000/v3` to <!-- keystone-api-legacy: pre-rename DNS documented by the upgrade runbook. -->
`http://<cr-name>.<namespace>.svc.cluster.local:5000/v3`. A CR without a
Gateway reports this URL in `status.endpoint` after reconciliation. When a
Gateway is configured, `status.endpoint` reports the configured public endpoint
or Gateway hostname instead. See the
[Keystone CRD Sub-Resource Naming Convention section](./keystone-crd.md#sub-resource-naming-convention).

### Refreshing Catalog Endpoints

The bootstrap Job does not rerun when the CR generation changes. Its rerun key
is the admin-password digest, so changing the image, configuration, or another
spec field does not refresh the catalog URLs. After the Service rename, the
existing `identity` service catalog can therefore retain the old internal and
admin URLs. The catalog self-heal path is to run `keystone-manage bootstrap`
after a Generation bump when the catalog must be rebuilt. Otherwise update
those endpoints directly with the OpenStack CLI.

### Operator Workflows

The two supported operator workflows are a Generation bump, which lets the
bootstrap Job rebuild the catalog, and a manual `openstack endpoint set` when
only the renamed internal or admin URL needs correction.

List the `identity` service endpoints, then update the admin and internal
entries to the new Service DNS:

```bash
openstack endpoint list --service identity
openstack endpoint set <endpoint-id> \
  --url http://<cr-name>.<namespace>.svc.cluster.local:5000/v3
```

Run the command once for each admin and internal endpoint ID. The public
endpoint is configured separately through the Gateway and bootstrap settings;
the Service rename changes only the internal Service DNS.

### Manual Cleanup of Legacy Sub-Resources

The renamed sub-resources are new objects with new `metadata.uid` values and
fresh `ownerReferences` to the Keystone CR. The legacy `<cr-name>-api` <!-- keystone-api-legacy: pre-rename name documented by the upgrade runbook. -->
sub-resources from earlier operator releases carry their own owner references
to the same Keystone CR, but the current reconciler does **not** issue
`Delete` calls for them — it simply stops reconciling those names. As a
result, on an upgraded cluster the legacy objects persist alongside the new
bare-name objects until an operator removes them.

::: danger Cleanup is operator-driven, not automatic
There is currently no controller-side garbage collection of legacy
sub-resources. Because those objects retain valid
`ownerReferences` to the still-existing Keystone CR, the Kubernetes garbage
collector will not delete them on its own. Operators upgrading across the
rename boundary must remove them by hand. Skipping this step leaves stale
Deployments/Services/PDBs/HPAs/HTTPRoutes/NetworkPolicies in the namespace,
which can confuse `kubectl get`, score against `ResourceQuota`, and — in
the case of the legacy Service — keep an unused ClusterIP routable.
:::

Run the following commands once per upgraded namespace, substituting
`<namespace>` and `<cr-name>` (the value of `metadata.name` on the
Keystone CR). Each command is safe to re-run: `--ignore-not-found` makes
the deletes idempotent, so re-applying the runbook on a partially cleaned
namespace is a no-op for already-removed objects.

```bash
# Core API sub-resources (always present on a pre-rename cluster).
kubectl -n <namespace> delete deployment              <cr-name>-api --ignore-not-found  # keystone-api-legacy: targets the pre-rename Deployment.
kubectl -n <namespace> delete service                 <cr-name>-api --ignore-not-found  # keystone-api-legacy: targets the pre-rename Service.
kubectl -n <namespace> delete poddisruptionbudget     <cr-name>-api --ignore-not-found  # keystone-api-legacy: targets the pre-rename PodDisruptionBudget.

# Optional sub-resources — delete only if the corresponding spec.* field
# was set on the pre-upgrade CR. Running them unconditionally is safe
# because of --ignore-not-found.
kubectl -n <namespace> delete horizontalpodautoscaler <cr-name>-api --ignore-not-found  # keystone-api-legacy: targets the pre-rename HPA.
kubectl -n <namespace> delete networkpolicy           <cr-name>-api --ignore-not-found  # keystone-api-legacy: targets the pre-rename NetworkPolicy.
kubectl -n <namespace> delete httproute.gateway.networking.k8s.io \
                                                      <cr-name>-api --ignore-not-found  # keystone-api-legacy: targets the pre-rename HTTPRoute.
```

Deleting the legacy `Deployment` cascades to its `ReplicaSet`s and `Pod`s
through the standard Kubernetes ownerReference chain; no extra cleanup of
those child objects is required.

After the deletes complete, verify the namespace contains only the new
bare-name sub-resources:

```bash
kubectl -n <namespace> get deployment,service,pdb,hpa,networkpolicy,httproute.gateway.networking.k8s.io \
  --selector=app.kubernetes.io/name=keystone,app.kubernetes.io/instance=<cr-name>
```

A successful upgrade shows exactly one row per kind, all named `<cr-name>`
(without the `-api` suffix). Any row still ending in `-api` indicates a
missed delete — re-run the corresponding `kubectl delete` above.

::: warning Legacy resources are not cleaned up automatically
A cleanup reconciler handles remote children, but it does not remove legacy
`<cr-name>-api` resources. The operator will not delete these leftovers on
later reconciles; use the manual cleanup commands above.
:::

---

## Limitations

1. **Sequential upgrades only.** Skip-level (SLURP) upgrades are not yet supported.
   Each intermediate release must be applied in order.

2. **No automatic rollback.** If an upgrade fails, manual intervention is required.
   The operator never reverts automatically. You can abort an in-flight upgrade
   before the contract phase by reverting `spec.image.tag` to
   `status.installedRelease` (see
   [Aborting an Upgrade](#aborting-an-upgrade)).

3. **Single-service scope.** This feature covers only the Keystone operator's
   internal upgrade flow. Cross-service upgrade orchestration is handled by the
   c5c3-operator.

4. **Upgrade Job resources.** The upgrade Jobs take their resources, priority
   class and node placement from `spec.jobs`, falling back to
   `spec.deployment` (see [JobSpec](./keystone-crd.md#jobspec)). Unset, each
   requests `70m` CPU and runs with `368Mi` memory as request and limit.

5. **Image compatibility required.** The `db_sync --expand`, `--migrate`, and
   `--contract` flags must be supported by the Keystone container image. If the
   image does not support these flags, the upgrade Jobs will fail with a clear
   error condition.
