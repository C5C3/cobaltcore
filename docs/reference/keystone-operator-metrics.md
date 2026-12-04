---
title: Keystone Operator Prometheus Metrics
quadrant: operator
---

# Keystone Operator Prometheus Metrics

Reference catalogue for the Keystone-specific Prometheus collectors and the
controller-runtime reconcile-time histogram used by the Keystone operator.
Other default collectors on the shared metrics endpoint are outside this
catalogue. The metric names, label sets, and histogram buckets below are
authoritative for the listed collectors. The
sub-reconciler duration and error metrics are verified by the tests in
[`internal/common/instrumentation`](https://github.com/c5c3/cobaltcore/blob/main/internal/common/instrumentation/instrumentation_test.go);
the per-CR collectors by
[`collectors_test.go`](https://github.com/c5c3/cobaltcore/blob/main/operators/keystone/internal/metrics/collectors_test.go);
and `dashboards/dashboard_test.go` fails the build if the bundled Grafana
dashboard references a metric the operator does not register.

The sub-reconciler duration/error pair
(`keystone_operator_reconcile_duration_seconds` and
`keystone_operator_reconcile_errors_total`) is shared with the other
CobaltCore OpenStack operators. It lives in the
[`internal/common/instrumentation`](https://github.com/c5c3/cobaltcore/blob/main/internal/common/instrumentation/instrumentation.go)
package and is exposed as the instrumenter declared beside the glue in
`internal/controller/instrumentation.go`. Both the sub-reconciler vectors and
the per-CR collectors (rotation age and `db_sync`) register on the
controller-runtime registry once at operator startup through `RegisterMetrics()`,
which `main.go` calls before setting up controllers. A duplicate registration
returns an error during startup, so the operator does not panic during
reconciliation. The per-CR collectors live in
[`operators/keystone/internal/metrics/collectors.go`](https://github.com/c5c3/cobaltcore/blob/main/operators/keystone/internal/metrics/collectors.go)
and are registered by `RegisterMetrics()` via their `Register()` function.
All collectors attach to the controller-runtime registry
(`sigs.k8s.io/controller-runtime/pkg/metrics`) and are served on the
operator's metrics listener at `:8080/metrics` by default; see
[How to enable the Keystone operator metrics endpoint](../guides/keystone/enable-keystone-operator-metrics.md)
for cluster-side configuration.

## Metric summary

| Metric | Type | Labels | Purpose |
| --- | --- | --- | --- |
| `keystone_operator_reconcile_duration_seconds` | Histogram | `sub_reconciler` | Latency of each sub-reconciler invocation |
| `keystone_operator_reconcile_errors_total` | Counter | `sub_reconciler`, `condition_type` | Count of non-nil sub-reconciler error returns by mapped Ready condition type |
| `keystone_operator_key_rotation_age_seconds` | Gauge | `keystone`, `namespace`, `key_type` | Age of the most recent successful Fernet/credential/admin-password rotation |
| `keystone_operator_db_sync_total` | Counter | `keystone`, `namespace`, `result` | Terminal `db_sync` Job outcomes |
| `keystone_operator_db_sync_duration_seconds` | Histogram | `keystone`, `namespace` | Wall-clock duration of terminated `db_sync` Jobs |
| `controller_runtime_reconcile_time_seconds` | Histogram | `controller` | End-to-end `Reconcile` latency (externally provided by controller-runtime) |

The last row is not a `keystone_operator_*` metric: controller-runtime
exports `controller_runtime_reconcile_time_seconds` out of the box for
every controller, keyed by the `controller` label (`keystone` for this
operator). Unlike `keystone_operator_reconcile_duration_seconds`, which
samples only the sub-reconciler functions, this histogram samples the whole
`Reconcile` call, including controller orchestration and status updates. It
does not include watch-event delivery before the call. Use it for end-to-end
reconcile-latency SLOs.

---

## `keystone_operator_reconcile_duration_seconds`

Wall-clock duration of a single sub-reconciler invocation in seconds.

| Attribute | Value |
| --- | --- |
| Type | Histogram |
| Labels | `sub_reconciler` |
| Buckets (seconds) | `0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30` |
| Call site | `instrumenter.Instrument` in `operators/keystone/internal/controller/instrumentation.go` |

**Label cardinality.** The `sub_reconciler` value comes from the 18 keys of
`subReconcilerConditionTypes`, so the series count is bounded regardless of
how many Keystone CRs exist. The metric omits a `keystone`/`namespace` label
to keep cardinality fleet-independent; per-CR attribution is
available via logs.

**Example PromQL.** p95 per sub-reconciler over the last 5 minutes:

```promql
histogram_quantile(
  0.95,
  sum by (sub_reconciler, le) (
    rate(keystone_operator_reconcile_duration_seconds_bucket[5m])
  )
)
```

---

## `keystone_operator_reconcile_errors_total`

Count of non-nil sub-reconciler error returns, partitioned by the
sub-reconciler and its mapped Ready condition type.

| Attribute | Value |
| --- | --- |
| Type | Counter |
| Labels | `sub_reconciler`, `condition_type` |
| Call site | `instrumenter.Instrument` (on non-nil error return) |

**Label cardinality.** The expected `sub_reconciler` values are the 18 keys
of `subReconcilerConditionTypes`. The `condition_type` label normally uses
the 16 Ready sub-condition types listed in `subConditionTypes`; an unmapped
name emits `UNKNOWN` to make instrumentation drift visible. The mapping is
one-to-one for most entries; the exceptions (`Secrets`, `DBConnectionSecret`,
and `Config` all map to `SecretsReady`) collapse into fewer distinct
(sub_reconciler, condition_type) pairs in practice.

The counter is **not pre-created**; a (sub_reconciler, condition_type)
series only appears after its first error, so a healthy fleet emits no
series for this metric.

**Example PromQL.** Error rate per sub-reconciler over the last 5 minutes:

```promql
sum by (sub_reconciler) (
  rate(keystone_operator_reconcile_errors_total[5m])
)
```

---

## `keystone_operator_key_rotation_age_seconds`

Age in seconds of the most recent successful key rotation for a given
Keystone CR and key type, measured as `time.Since(rotation-completed-at)`
at reconcile time.

| Attribute | Value |
| --- | --- |
| Type | Gauge |
| Labels | `keystone`, `namespace`, `key_type` |
| Call site | `reconcileFernetKeys` / `reconcileCredentialKeys` / `reconcilePasswordRotation` on every reconcile pass |

**`key_type` values.** `fernet`, `credential`, or `admin-password`.

**`admin-password` caveat.** For `key_type="admin-password"` the gauge
follows the rotation timestamp copied to the push-source Secret. The new
password becomes live only after ESO mirrors it to OpenBao, the
`keystone-admin` ExternalSecret syncs it back, and bootstrap re-runs
(~1h+). While that propagation is pending, the gauge follows the staged
password timestamp even though the previous password remains live, so it
under-reports the age of the active password.

**Annotation source.** The gauge reads the
`cobaltcore.c5c3.io/rotation-completed-at` annotation from the production
Secret first. `CommitStaged` copies the timestamp written by the rotation
CronJob onto that Secret, where it remains after the staging Secret is deleted.
The gauge recomputes `time.Since(completedAt)` on every reconcile. Before the
first rotation is applied, the production Secret has no annotation, so the
lookup falls back to the staging Secret.

**When the gauge is not updated.** The lookup silently skips absent or
malformed `cobaltcore.c5c3.io/rotation-completed-at` annotations. If both
Secrets lack a timestamp before any rotation, no series is created for that
CR. `absent(...)` detects only when no matching series exists anywhere in the
fleet; it cannot identify a CR with no series. If a previously valid
timestamp is removed or becomes malformed,
the gauge keeps its last value until a valid timestamp is read again or the
CR is deleted. `CommitStaged` emits `RotationAnnotationInvalid` for malformed
Fernet/credential staging timestamps and
`AdminPasswordRotationAnnotationInvalid` for admin-password timestamps.
Staging-payload validation rejections emit `RotationRejected` for
Fernet/credential or `AdminPasswordRotationRejected` for admin-password (see
[Keystone Controller Events](./keystone/keystone-events.md)). The rejection
path returns no reconcile error, so the rejection itself does not increment
`keystone_operator_reconcile_errors_total`.

**Series lifecycle.** When a Keystone CR is deleted, every rotation-age
series tagged with that (keystone, namespace) pair is dropped by
`DeleteForKeystone` in `reconcileDelete`, preventing orphan series
from accumulating over the CR lifetime.

**Example PromQL.** Alert if any rotation is older than 14 days:

```promql
max by (keystone, namespace, key_type) (
  keystone_operator_key_rotation_age_seconds
) > (14 * 86400)
```

---

## `keystone_operator_db_sync_total`

Count of DB-related Job terminal transitions per Keystone CR, labelled
by the terminal state.

| Attribute | Value |
| --- | --- |
| Type | Counter |
| Labels | `keystone`, `namespace`, `result` |
| Call site | `reconcileDatabase`, `reconcileExpand`, `reconcileMigrate`, `reconcileContract` on each Job's first terminal transition |

**Covered Jobs.** The counter aggregates terminal transitions from every
DB-related Job the operator runs against the Keystone CR:

- `<keystone>-db-sync`: non-upgrade schema sync (`reconcileDatabase`).
- `<keystone>-schema-check`: post-`db_sync` drift detection.
- `<keystone>-db-expand`, `-db-migrate`, and `-db-contract`: the three
  phases of the expand-migrate-contract upgrade flow.

This deliberate aggregation keeps the dashboard panel and failure-rate
alerts populated during upgrades. The counter does
NOT carry a per-phase label; use the matching `DatabaseReady` condition
reasons (`DBSyncFailed`, `ExpandFailed`, `MigrateFailed`, `ContractFailed`,
`SchemaDriftDetected`) on the CR to attribute a failure to a specific
phase.

**`result` values.** `succeeded` (Job `Complete=True`) or `failed` (Job
`Failed=True`).

**Single-emit guarantee.** Each phase is guarded by an independent
transition predicate keyed on the Job UID and persisted via the
`cobaltcore.c5c3.io/last-<phase>-job-uid` annotation on the Keystone CR;
repeated reconciles observing the same terminated Job contribute at
most one increment, so polling does not inflate the counter. The
annotation patch is committed BEFORE the metric is recorded so a
transient apiserver failure cannot cause the next reconcile to
double-count the same Job UID; on patch failure the metric is deferred
to the next reconcile, an Info-level log line is emitted, and a
`Warning` event with reason `DBSyncMetricEmissionDeferred` is recorded
on the Keystone CR so persistent apiserver failures are visible at
default log verbosity and via `kubectl describe keystone`.

**Series lifecycle.** Deleted alongside the per-CR rotation-age gauge
in `DeleteForKeystone` when the Keystone CR is removed.

**Example PromQL.** DB-related failure rate (any phase) over the last hour:

```promql
sum by (keystone, namespace) (
  rate(keystone_operator_db_sync_total{result="failed"}[1h])
)
```

---

## `keystone_operator_db_sync_duration_seconds`

Duration in seconds of terminated DB-related Jobs, measured as
`condition.LastTransitionTime − Job.CreationTimestamp`.

| Attribute | Value |
| --- | --- |
| Type | Histogram |
| Labels | `keystone`, `namespace` |
| Buckets (seconds) | `1, 5, 10, 30, 60, 120, 300, 600` |
| Call site | `reconcileDatabase`, `reconcileExpand`, `reconcileMigrate`, `reconcileContract` on each Job's first terminal transition |

The histogram records one sample per terminated DB-related Job
(`db_sync`, `schema-check`, `db-expand`, `db-migrate`, `db-contract`),
regardless of `result`. Use `keystone_operator_db_sync_total{result="failed"}`
to scope alerting to failures only; use this histogram to compare sync
durations.

**Example PromQL.** p95 `db_sync` duration over the last 24 hours:

```promql
histogram_quantile(
  0.95,
  sum by (keystone, namespace, le) (
    rate(keystone_operator_db_sync_duration_seconds_bucket[24h])
  )
)
```

---

## Reconcile duration SLOs

These service-level objectives make the reconcile hot path measurable, so
a latency regression shows up against a documented target instead of only
as a subjective "the operator feels slow". They are expressed against the
same histograms the bundled dashboard plots.

| Regime | Signal | Objective |
| --- | --- | --- |
| Steady state (all conditions `True`, single CR) | `keystone_operator_reconcile_duration_seconds` per `sub_reconciler` | p95 ≤ **300 ms** |
| Steady state (all conditions `True`, single CR) | `controller_runtime_reconcile_time_seconds{controller="keystone"}` | p95 ≤ **2 s** |
| Reconcile pass while rotation or `db_sync`/bootstrap Jobs are active | `keystone_operator_reconcile_duration_seconds` per `sub_reconciler` | p95 ≤ **2 s** |

The steady-state per-sub-reconciler target is what the hot-path
optimisations (probe caching, config-render gating, redundant-read
elimination) are measured against; the end-to-end target covers the
orchestration and status-update work that
`keystone_operator_reconcile_duration_seconds` does not sample, which is
why it uses the built-in `controller_runtime_reconcile_time_seconds`
histogram.

**Steady-state per-sub-reconciler p95:**

```promql
histogram_quantile(
  0.95,
  sum by (sub_reconciler, le) (
    rate(keystone_operator_reconcile_duration_seconds_bucket[5m])
  )
)
```

**End-to-end p95:**

```promql
histogram_quantile(
  0.95,
  sum by (le) (
    rate(controller_runtime_reconcile_time_seconds_bucket{controller="keystone"}[5m])
  )
)
```

The [reconcile-performance benchmark](./testing/reconcile-performance-benchmark.md)
scripts a 1/5/25-CR run and reports these percentiles, and can gate on the
steady-state end-to-end p95 as a regression check.

---

## Enabling the ServiceMonitor

The Helm chart ships an opt-in `monitoring.coreos.com/v1` ServiceMonitor. Enable it via `values.yaml`:

```yaml
# values.yaml fragment
monitoring:
  serviceMonitor:
    enabled: true
    interval: 30s
```

The ServiceMonitor selector targets the operator Service by
`operator-library.selectorLabels` on port `metrics`, scraping the path
`/metrics` at the configured interval. Prometheus-operator CRDs
(`ServiceMonitor`) must be installed in the cluster; the chart does
**not** install them. For the end-to-end operator-side enablement flow,
see
[How to enable the Keystone operator metrics endpoint](../guides/keystone/enable-keystone-operator-metrics.md).

---

## Related

- [Keystone Reconciler Architecture — Metrics Instrumentation](./keystone/keystone-reconciler.md#metrics-instrumentation): the `instrumenter.Instrument` contract and the rule that every new sub-reconciler must be wrapped.
- [Observability & Diagnostics](../guides/observability.md) covers human-facing status, conditions, and events.
- [How to enable the Keystone operator metrics endpoint](../guides/keystone/enable-keystone-operator-metrics.md) describes cluster-side Prometheus/Grafana configuration.
- [`operators/keystone/dashboards/keystone-operator.json`](../../operators/keystone/dashboards/keystone-operator.json) is the Grafana dashboard that consumes these metrics.
