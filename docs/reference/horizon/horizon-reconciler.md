---
title: Horizon Reconciler Architecture
quadrant: operator
---

# Horizon Reconciler Architecture

The Horizon controller runs the shared table-driven pipeline
(`internal/common/reconcile`) with eight sub-reconcilers and one unnamed prune step. The
sub-reconcilers emit metrics under the `horizon_operator` prefix:
(`horizon_operator_reconcile_duration_seconds`,
`horizon_operator_reconcile_errors_total`). The pipeline stops when a step
returns a non-zero result or an error. The controller funnels each exit
through status aggregation and returns the result or error.

The pass around the pipeline runs on `lifecycle.Service`
(`internal/common/lifecycle`), the shared driver of the service controllers. It
handles deletion before suspension, resolves the target cluster, installs the
remote-children finalizer on a CR that names a target cluster, and then calls
the pipeline;
[Operator Contracts](../operator-contracts.md#lifecycle-stages) describes the
stages for every controller.

## Pipeline

![The sub-reconciler pipeline of the Horizon operator. A pass runs its entries one after another and ends at the first that returns a requeue or an error: NetworkPolicy, Secrets, Config, Deployment, an unnamed prune step, then a parallel group of HTTPRoute, HealthCheck, HPA and VPA. Every member of the group starts; on success, the group returns the shortest requeue, while any member error returns an error. Each named sub-reconciler sets its condition; Config may also set informational ExtraConfigHealthy, and the prune step has no condition of its own. A prune failure flips ConfigReady. Secrets passes the secret-key hash and Config the ConfigMap name to Deployment. Deployment requeues until every pod runs the current template and then sets status.endpoint. Config never requeues. The early exit and the full pass both end in the status write, which aggregates Ready from the sub-conditions and writes the status only when it changed.](../../diagrams/service-horizon-pipeline.svg)

The figure draws the pattern the Keystone operator set: a lane of steps that
ends the pass at the first requeue or error, and a group whose members all run.
[Reconciliation Flow](../keystone/keystone-reconciler.md#reconciliation-flow)
describes that pattern in full.

| Step | What it does | Condition |
| --- | --- | --- |
| NetworkPolicy | Creates/deletes the NetworkPolicy; refuses an empty ingress list (fail-closed) | `NetworkPolicyReady` |
| Secrets | Gates on the secret store the Horizon selected via `spec.secretStoreRef` (a `ClusterSecretStore`, default `openbao-cluster-store`, or a namespaced `SecretStore` resolved in the Horizon's own namespace by `secrets.GateStoreReady`) and the ESO-synced `SECRET_KEY` Secret; digests the key material for the rollout annotation | `SecretsReady` |
| Config | Renders `local_settings.py` (signed-cookie sessions, or with `spec.session.backend: Cache` the cache session engine, `SESSION_CACHE_ALIAS = "sessions"` and a second `CACHES` alias `sessions` with a name-scoped `KEY_PREFIX`; `CACHES` with an image-scoped `KEY_PREFIX` on `default` and, for `PyMemcacheCache`, 1 s pymemcache timeouts with `ignore_exc` in `OPTIONS`, and a per-process `template_fragments` alias (`LocMemCache`) for Django's template fragment cache, `OPENSTACK_KEYSTONE_URL`, `OPENSTACK_ENDPOINT_TYPE = "internalURL"`, `OPENSTACK_REQUEST_TIMEOUT = 30`, `LOGGING`, offline-compression settings, the `WEBSSO_*` / `OPENSTACK_KEYSTONE_MULTIDOMAIN_*` blocks, merged `extraConfig`) into an immutable content-addressed ConfigMap. A `spec.session` that breaks a rule of the validating webhook fails the render, and no ConfigMap is written | `ConfigReady` |
| Deployment | Ensures the uWSGI Deployment (`--processes` and `--threads` from `spec.uwsgi`, two and four when unset, with the memory default sized from the same pair; login-page readiness/startup probes, `HORIZON_SECRET_KEY` env var, secret-key-hash pod annotation), the Service (port 8080), and the PDB. While any replica still runs an earlier pod template it reports `WaitingForDeployment` and requeues after 10 s, so an available Deployment whose new pods fail never reads as ready. Once every replica runs the current template it sets `status.endpoint` | `DeploymentReady` |
| (prune) | Uninstrumented retention sweep of historical config ConfigMaps (retain 3 + current). It runs only behind a converged rollout, so no pod still mounts a ConfigMap it deletes; failures flip `ConfigReady` |  |
| HTTPRoute | Full `spec.gateway` lifecycle; reflects the Gateway's Accepted condition | `HTTPRouteReady` |
| HealthCheck | HTTP GET of the cluster-local login page through the shared TTL probe cache. Rendering it exercises Django routing, templates, and the static-asset manifest without a live Keystone | `HorizonAPIReady` |
| HPA | Creates/deletes the HorizontalPodAutoscaler | `HPAReady` |
| VPA | [`reconcileVPA`](../keystone/keystone-reconciler.md#reconcilevpa) applies or removes the VerticalPodAutoscaler of the dashboard Deployment through the shared VPA flow; reports `VPANotInstalled` for an opt-in on a cluster without the VPA | `VPAReady` |

NetworkPolicy runs first, because it builds the policy from the spec alone: the
dashboard pods start under the policy the current spec requests.

## Conditions

The aggregate `Ready` condition is `True` (reason `AllReady`) when all eight
sub-conditions are `True` for the current generation and the pass succeeds. A
missing, stale or unready condition gives `NotAllReady`, and a failed pass with
all eight conditions current and true gives `ReconcileError`; see
[Ready aggregation](../operator-contracts.md#ready-aggregation).

| Type | True reasons | False reasons |
| --- | --- | --- |
| `SecretsReady` | `SecretsAvailable` | `TargetClusterUnavailable`, `SecretStoreNotReady`, `ClusterSecretStoreUnsupported`, `WaitingForSecretKey` |
| `ConfigReady` | `ConfigRendered` | `ConfigError` |
| `DeploymentReady` | `DeploymentReady` | `WaitingForDeployment` |
| `HTTPRouteReady` | `HTTPRouteAccepted`, `HTTPRouteNotRequired` | `HTTPRouteNotAccepted`, `GatewayAPINotInstalled`, `CapabilityProbeFailed` |
| `HorizonAPIReady` | `APIHealthy` | `APIUnhealthy`, `EndpointNotReady`, `HealthCheckTimeout`, `ConnectionFailed`, `HealthCheckFailed` |
| `HPAReady` | `HPAReady`, `HPANotRequired` | — (errors propagate) |
| `VPAReady` | `VPAReady`, `VPANotRequired` | `VPANotInstalled`, `CapabilityProbeFailed`, `VPAError` |
| `NetworkPolicyReady` | `NetworkPolicyReady`, `NetworkPolicyNotRequired` | — (errors propagate) |

`TargetClusterUnavailable` is set ahead of every sub-reconciler, when
`spec.targetClusterRef` names a target cluster that is not registered or no
longer resolves. The message carries the resolver's error, the CR requeues after
15 seconds, and nothing is created on any cluster. See
[Target Clusters](../target-clusters.md).

### Suspension

`spec.suspend: true` ends every pass right after the deletion branch, before the
target cluster is resolved, a finalizer is added or any sub-reconciler runs.
`GateSuspend` in `internal/common/reconcile/suspend.go` sets `Suspended=True`
with reason `ReconciliationSuspended` and returns an empty result. Nothing
requeues the CR: no health probe runs, so the re-probe requeue stops as well.
The exception is a failed status write by the gate, on suspend or on resume.
On a 409 Conflict the gate logs the Info line
`status update conflict, requeueing` and requeues the pass after
`RequeueNextPass` (1 s), which retries the write. On any other failure it
returns the wrapped error, and controller-runtime retries the pass with its
error backoff.
`Ready` and `status.observedGeneration` keep the values of the last full pass,
and a spec change made meanwhile shows as `status.observedGeneration` below
`metadata.generation`. `Suspended` is never part of the `Ready` aggregation.
Clearing `spec.suspend` bumps the generation, which starts the next pass: the
gate removes the condition and the pass runs in full.

The rollouts the pipeline drives stop with it. A `SECRET_KEY` that changes in
its Secret in the meantime reaches the pods only after the resume. Deleting a
suspended CR runs the deletion path as usual, because it comes before the gate.

The gate emits two Normal events, on a transition only and never on the steady
pass of a suspended CR: `ReconciliationSuspended` (`Reconciliation suspended by
spec.suspend`) when the CR becomes suspended, and `ReconciliationResumed`
(`Reconciliation resumed: spec.suspend is cleared`) when `spec.suspend` is
cleared on a suspended CR.

## Requeue semantics

| Interval | Used by |
| --- | --- |
| 10s | Deployment readiness and rollout polling, HTTPRoute acceptance, health-check retry |
| 15s | ESO secret gate polling |
| 30s TTL | Health-probe cache (a passing login-page probe is reused within the TTL); a converged pass requeues when the entry expires, so the dashboard is probed again |

## Rotation and deletion

- **`SECRET_KEY` rotation** happens at the OpenBao source: when ESO re-syncs
  the Secret, the Secrets step produces a new digest, the pod-template
  annotation changes, and the Deployment rolls. The key is consumed via an
  environment variable, so a restart is required for it to take effect.
- **Deletion needs no finalizer** on the management cluster: every owned
  resource is namespace-scoped and carries a controller owner reference, so
  Kubernetes garbage collection reclaims the whole set when the CR is deleted.
  Such a CR leaves etcd on the Delete, and the pass that finds it gone drops
  its health-probe cache entry.
  A projection on a target cluster carries no owner reference that cluster can
  resolve, so a Horizon with a `targetClusterRef` carries the
  `openstack.c5c3.io/remote-children` finalizer instead, installed only once
  the target has resolved. While the target does not resolve during the
  deletion, the CR reports `SecretsReady=False` with reason
  `TargetClusterUnavailable` and requeues after 15 s; once `AbandonAfter`
  (5 minutes) has passed since the deletion timestamp, the finalizer is
  released without reaching the projection and a `RemoteChildrenAbandoned`
  Warning names what stays behind.
  `commonreconcile.SweepRemoteChildren` deletes its children there and then
  releases the finalizer with one update through
  `commonreconcile.RemoveFinalizer`; a completed sweep also drops the
  health-probe cache entry. A 404 on the update means an earlier pass
  already released the CR, and the pass ends. A 409 means the pass read a stale
  copy: it logs the Info line `finalizer removal conflict, requeueing` and
  requeues after `RequeueNextPass` (1 s), so the next pass sweeps again from a
  fresh read. Any other failure returns the wrapped error, and
  controller-runtime retries the pass with its error backoff. See
  [Target Clusters](../target-clusters.md).

## Watches

Beyond the owned resources, the controller watches Secrets (indexed reverse
lookup on `spec.secretKeyRef.name`, plus group-scoped owner references), the
referenced Memcached resources when that CRD is installed, and both
OpenBao-backed store kinds: the
cluster-scoped `ClusterSecretStore` and the namespaced `SecretStore`. A change
to a referenced Memcached resource's `status.serverList` triggers a config
render. Store changes use `storeToHorizonMapper` (the shared
`watch.StoreRefFanOut`), which enqueues only the Horizon CRs whose effective
`spec.secretStoreRef` resolves to the changed store, so upstream
credential and backend changes retrigger reconciliation without waiting for
a periodic requeue. The `ClusterSecretStore` watch is not registered when the
operator runs with `--namespace` because its Role cannot grant access to the
cluster-scoped resource; in that mode, selecting one sets
`SecretsReady=False` with reason `ClusterSecretStoreUnsupported`. The
HTTPRoute watch is registered only when the Gateway API CRD is installed on
the management cluster. Without it, a local Horizon
with `spec.gateway` gets `HTTPRouteReady=False` with reason
`GatewayAPINotInstalled` instead of crashing the controller. Setup treats a
RESTMapper error other than a no-match as fatal after three attempts, so the
operator never starts without the watch for a kind its cluster serves at that
moment. That setup probe answers for CRs without a
`spec.targetClusterRef`; a CR that names a target cluster has the kind probed
against that cluster's RESTMapper on every pass, so the verdict matches the
cluster where its children are created.

## WebSSO and multi-domain rendering

`reconcileConfig` renders `spec.websso` and `spec.multiDomain` into the
`WEBSSO_*` and `OPENSTACK_KEYSTONE_MULTIDOMAIN_*` Django settings
(`webSSOSettings` / `multiDomainSettings` in `reconcile_config.go`).

A **nil or disabled** block emits nothing at all, so a CR that never opts into
federated login renders byte-identically to the pre-websso operator. The
Keystone reconciler uses the same convention for a nil federation projection. Empty
optional settings are omitted rather than rendered as empty values: an empty
`WEBSSO_IDP_MAPPING` dict or `WEBSSO_KEYSTONE_URL` string would each override an
upstream default with something meaningless.

Two settings are operator-pinned and are not part of the typed surface:

- `WEBSSO_USE_HTTP_REFERER = False`, because `spec.keystoneEndpoint` is by
  contract the cluster-local Service URL. With the upstream default (`True`)
  `openstack_auth` would validate the returned token against the external
  gateway URL derived from the browser's `Referer`, resolved server-side from
  inside the pod.
- `SECURE_PROXY_SSL_HEADER = ["HTTP_X_FORWARDED_PROTO", "https"]`, rendered by
  `defaultSettings` when `spec.gateway` is set. A Gateway terminates TLS and
  forwards plain HTTP, so Django's `request.is_secure()` would otherwise be
  false and the origin it sends Keystone (`build_absolute_uri("/auth/websso/")`)
  would carry an `http://` scheme that no `https://` `trusted_dashboard` entry
  matches. Gating on the Gateway is what makes trusting the header safe: Envoy
  overwrites `X-Forwarded-Proto` on ingress, so a client cannot spoof it through
  the proxy.

`spec.extraConfig` still wins the render-time merge for every setting, so a CR
that bypassed the validating webhook keeps the escape hatch. The webhook rejects
declaring a setting in **both** the typed block and `extraConfig`, since the
override would silently drop the typed block.
