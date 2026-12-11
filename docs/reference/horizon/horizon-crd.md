---
title: Horizon CRD
quadrant: operator
---

# Horizon CRD

`horizons.horizon.openstack.c5c3.io/v1alpha1`, kind `Horizon`. The CRD is
generated from `operators/horizon/api/v1alpha1/horizon_types.go`; the Helm
chart ships a synced copy (`make sync-crds` / `make verify-crd-sync`).

## Spec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `deployment` | `DeploymentSpec` | no | Shared pod-level knobs: `replicas` (default 3), `resources` (resolved per resource when the pod is rendered: 70m CPU request, no CPU limit, and memory sized from the uWSGI counts of [`uwsgi`](#uwsgispec), 912Mi as request and limit at the default two processes of four threads, see the [resource defaults](../keystone/keystone-crd.md#resource-defaults)), `terminationGracePeriodSeconds`, `preStopSleepSeconds`, `strategy`, `topologySpreadConstraints`, `priorityClassName`, and the node placement `nodeSelector`, `tolerations` and `affinity` (see [NodePlacementSpec](../keystone/keystone-crd.md#nodeplacementspec)). Horizon runs no Job, so it has no `spec.jobs` block |
| `deployment.verticalAutoscaling` | [`*VerticalAutoscalingSpec`](../keystone/keystone-crd.md#verticalautoscalingspec) | no | Opts the Horizon dashboard Deployment into a VerticalPodAutoscaler that controls the requests of its containers; see [VerticalAutoscalingSpec](../keystone/keystone-crd.md#verticalautoscalingspec). Rejected beside `spec.autoscaling`, which scales the same Deployment. On a cluster without the VPA, `VPAReady` turns False with reason `VPANotInstalled`. |
| `image` | `ImageSpec` | yes | Container image; at least one of `tag` or `digest` (shared CEL rule). With both, the digest decides what runs and the tag names the release |
| `cache` | `CacheSpec` | yes | Memcached backing the Django cache. Exactly one of `clusterRef` (managed) or `servers` (brownfield); `backend` is a Django cache backend path, defaulted to `django.core.cache.backends.memcached.PyMemcacheCache`. The operator renders `CACHES["default"]["KEY_PREFIX"]` as `horizon-` plus the first 12 hex characters of the SHA-256 of the image reference (`repository:tag` or `repository@digest`), so Horizon releases that share one Memcached never read each other's entries in `default` and an image change starts with a cold cache. The prefix follows the spec and the operator never resolves the running digest: two builds pushed behind one tag share a prefix. When `backend` is `PyMemcacheCache` (the default when it is empty), the operator also renders `CACHES["default"]["OPTIONS"]` as `{"connect_timeout": 1, "ignore_exc": True, "timeout": 1}`. Connection and operation timeouts are 1 s; `ignore_exc` turns pymemcache errors into misses. These timeouts bound cache calls, but cache-backed session creation can still fail during an outage (see [Cache sessions](./index.md#cache-sessions)). The operator adds no `OPTIONS` for other backends. With `spec.session.backend: Cache` the operator renders a second alias, `CACHES["sessions"]`, with the `BACKEND`, `LOCATION` and `OPTIONS` of `default` and a `KEY_PREFIX` of `horizon-sessions-` plus the first 12 hex characters of the SHA-256 of `<namespace>/<name>`, which does not follow the image. For every backend and every `spec.session` the operator also renders `CACHES["template_fragments"]` as `{"BACKEND": "django.core.cache.backends.locmem.LocMemCache"}`, the alias Django's `{% cache %}` tag prefers over `default`, so each uWSGI process keeps the Angular template fragment itself and the login page reads nothing from Memcached for it (see [Design decisions](./index.md#design-decisions)) |
| `keystoneEndpoint` | `string` | yes | The Keystone endpoint URL (`OPENSTACK_KEYSTONE_URL`); must match `^https?://` and parse with a host. Dashboard pods consume it server-side, so it must be reachable inside the cluster — for a colocated control plane use the cluster-local Service URL, not an externally routable address |
| `secretKeyRef` | `SecretRefSpec` | yes | Secret holding the Django `SECRET_KEY`; `key` defaults to `secret-key`. Injected as the `HORIZON_SECRET_KEY` env var, never into the ConfigMap |
| `gateway` | `*GatewaySpec` | no | External exposure via a Gateway API HTTPRoute on port 8080; requires `hostname` and `parentRef.name` |
| `networkPolicy` | `*NetworkPolicySpec` | no | Ingress restricted to TCP 8080 from the listed sources; egress auto-derived (DNS, the Keystone endpoint port, cache ports). At least one ingress source is required (fail-closed) |
| `autoscaling` | `*AutoscalingSpec` | no | HPA bounds, CPU/memory utilization targets and scaling behavior |
| `uwsgi` | [`*UWSGISpec`](#uwsgispec) | no | uWSGI process and thread counts of the dashboard container. When `nil` or a count is unset, the operator renders `DefaultUWSGIProcesses` (2) and `DefaultUWSGIThreads` (4) of the Horizon API package; neither the schema nor the webhook stores them |
| `podDisruptionBudget` | [`*PodDisruptionBudgetSpec`](../keystone/keystone-crd.md#poddisruptionbudgetspec) | no | Budget of the dashboard PodDisruptionBudget, `minAvailable` or `maxUnavailable`. When `nil`, the operator renders `minAvailable: 1` above a lower replica bound of one and `maxUnavailable: 1` at one. A set budget must allow one voluntary eviction at the lower replica bound |
| `logging` | `*LoggingSpec` | no | Django `LOGGING` dictConfig derivation: root `level`, `format`, `debug`, `perLoggerLevels`. Defaulted to `text`/`INFO`/`debug: false`. One stderr handler carries one formatter: `text` prints oslo.log's line format, `<date> <time>.<ms> <pid> <LEVEL> <logger> [-] <message>`, and `json` prints one JSON object per record through `oslo_log.formatters.JSONFormatter`, which the image must ship (both CobaltCore OpenStack Horizon images declare `oslo.log`). On an image without it, such as a custom image or a 2026.2 image built before `releases/2026.2/extra-packages.yaml` declared `oslo.log`, the dashboard fails to load with `Unable to configure formatter 'json'`, the new pods never turn Ready, and with the default rolling strategy the rollout stalls while the old pods keep serving. Move `spec.image` to an image that ships `oslo.log` before or with the operator upgrade, or keep `text` until then. The rendered `loggers` always name `django` at `INFO` (a `perLoggerLevels` entry for it wins), which drops the unformatted console handler Django's defaults attach to it, so each record is printed once, under `debug` too. The entry keeps Django's `mail_admins` handler, so with `debug` off a CR that sets `ADMINS` and the `EMAIL_*` settings through `extraConfig` still gets Django's error mails. Django sends each mail inside the request, on one of the two single-thread uWSGI processes, and its `EMAIL_TIMEOUT` default of `None` sets no SMTP timeout: a relay that accepts the connection and never answers blocks that process until an `EMAIL_TIMEOUT` set through `extraConfig` ends the wait. Unauthenticated requests produce mails too, through the `django.security` reports, for example a POST with more than 1000 fields or a disallowed `Host` header. `debug` maps to Django `DEBUG` and leaves the root level alone. A change of any field renders a new ConfigMap and rolls the Deployment |
| `extraConfig` | `map[string]JSON` | no | Free-form Django settings rendered after the operator defaults (user values win). `SECRET_KEY` is rejected by the webhook, and so are the session settings `spec.session` owns while it is set (see [SessionSpec](#sessionspec)). Overrides of operator-owned settings (for example `STATIC_ROOT`, `COMPRESS_OFFLINE`, `CACHES`, whose override drops the `template_fragments` alias, the image-scoped `KEY_PREFIX` and the pymemcache timeout `OPTIONS`, or `OPENSTACK_REQUEST_TIMEOUT`, the 30-second bound of every Keystone and service client the dashboard builds, which `OPENSTACK_REQUEST_TIMEOUT: 60` raises) are honored but reported via the `ExtraConfigHealthy` condition and an `ExtraConfigOwnedKeyOverride` Warning event |
| `websso` | `*WebSSOSpec` | no | Federated single-sign-on choices on the login page. When nil the operator renders no `WEBSSO_*` settings and the dashboard offers local credentials only. The c5c3 ControlPlane projects this from the federation backends attached to its Keystone child |
| `multiDomain` | `*MultiDomainSpec` | no | Multi-domain login: the domain field (or dropdown) on the login form, needed when users live in domains other than the default one — typically LDAP-backed. When nil the operator renders no `OPENSTACK_KEYSTONE_MULTIDOMAIN_*` settings |
| `session` | [`*SessionSpec`](#sessionspec) | no | Selects the store of the dashboard's Django sessions. When nil the operator renders signed-cookie sessions, the same module as `backend: SignedCookies`. `backend: Cache` keeps the sessions in the Memcached of `spec.cache` (see [Cache sessions](./index.md#cache-sessions)). A move between signed cookies (a nil block or `SignedCookies`) and `Cache`, in either direction, renders a new ConfigMap and rolls the Deployment. It logs every user out, repeatedly while old and new pods serve side by side, until the rollout completes. The c5c3 ControlPlane projects it from `spec.services.horizon.session` |
| `secretStoreRef` | `*SecretStoreRefSpec` | no | Selects the External Secrets store whose readiness gates `SecretsReady`: `kind` (`ClusterSecretStore` or `SecretStore`, default `ClusterSecretStore`) and a required non-empty `name`. When omitted, the operator uses the cluster-scoped `openbao-cluster-store`. A namespace-scoped operator cannot read a `ClusterSecretStore`, including this default; set `kind: SecretStore` and the name of a store in Horizon's namespace, or Horizon reports `SecretsReady=False` with reason `ClusterSecretStoreUnsupported`. The operator also waits for the ESO-synced `SECRET_KEY` Secret and creates no PushSecrets. The ControlPlane normally projects this field |
| `targetClusterRef` | `*TargetClusterRefSpec` | no | Names the registered target cluster where Horizon reconciles child resources: the Deployment, Service, ConfigMap, PodDisruptionBudget, and any configured HPA, VPA, NetworkPolicy, or HTTPRoute. The CR, status, finalizers, and admission webhooks stay on the management cluster. Horizon reads the ESO-provisioned `secretKeyRef` Secret on the selected cluster; it does not create that Secret. When omitted, children use the local cluster. `name` must be a non-empty DNS-1123 subdomain matching the registration Secret. **Immutable** (CEL transition rule): adding, removing, or renaming the ref strands children on the previously selected cluster; delete and recreate the CR instead. See [Target Clusters](../target-clusters.md) |
| `suspend` | `bool` | no | Pauses the operator's reconciliation of this Horizon. While it is `true` the operator creates, updates and deletes nothing for the CR: no provisioning, no rollout of spec changes, no release upgrade or schema migration, and no correction of drift in the objects it owns. Workloads that already run keep running. The CR reports `Suspended=True` and keeps its last `Ready` condition and `status.observedGeneration`. Deleting a suspended CR runs its deletion path as usual. Setting it to `false` or removing it resumes reconciliation. It is the only pause switch a Horizon has, since the CR runs no CronJob. `kubectl get horizons` shows the value in the Suspended column. See [Suspension](./horizon-reconciler.md#suspension). |

### Defaulting and validation

The mutating webhook applies the shared `DeploymentSpec` and `LoggingSpec`
defaults, sets an empty `cache.backend` to
`django.core.cache.backends.memcached.PyMemcacheCache`, and defaults
`secretKeyRef.key`. The validating webhook accumulates admission errors
instead of stopping at the first one. Among its checks are deployment
replica and termination bounds, resource requests, topology selectors,
PriorityClass references and node placement; image and cache rules; Keystone,
Gateway and NetworkPolicy fields; autoscaling; logging; Secret reference
fields; and typed login and session settings. The following sections describe
the `extraConfig`, PodDisruptionBudget, and session checks in more detail.

The API server cannot apply CEL to `extraConfig` keys because the map values
preserve unknown fields. The webhook rejects empty names, names that are not
Python identifiers, and `SECRET_KEY`. The settings renderer rechecks the
identifier grammar before writing `local_settings.py`.

The validating webhook also holds `spec.image.tag` to a release floor when
the tag parses as an OpenStack release; a digest-only image or a tag that names
no release, such as `latest`, is skipped. A tag below `2026.1`, the oldest
release this operator version supports, is rejected on create and whenever an
update changes it, with `must be 2026.1 or later: this operator version no
longer supports OpenStack releases below 2026.1`. An update that keeps a stored
tag below the floor is admitted with a warning, so an unrelated edit never
blocks the resource: `spec.image.tag "2025.2" is below 2026.1, the oldest
OpenStack release this operator version supports; the unchanged value is
admitted, but the operator renders the 2026.1 configuration for it. Set
spec.image.tag to 2026.1 or later.`

`spec.podDisruptionBudget` sets the budget of the dashboard PodDisruptionBudget
(see [PodDisruptionBudgetSpec](../keystone/keystone-crd.md#poddisruptionbudgetspec)). A CEL rule on
the block, repeated by the validating webhook, admits exactly one of
`minAvailable` and `maxUnavailable`. Two rules are webhook-only: each value
must be an integer of zero or more or a percentage from `0%` to `100%`, and
the budget must allow one voluntary eviction at the lower replica bound,
`spec.autoscaling.minReplicas` while it is set and `spec.deployment.replicas`
otherwise. An update that lowers either below what the budget tolerates is
rejected.

`spec.uwsgi.processes` and `spec.uwsgi.threads` carry `Minimum=1` in the
schema. The validating webhook repeats the bound for a negative count with
`processes must be at least 1 when set` and `threads must be at least 1 when
set`; zero is the unset value in Go, so an explicit `0` reaches only the schema,
which answers `should be greater than or equal to 1`. The rejection fixtures
`31-uwsgi-processes-zero.yaml` and `32-uwsgi-threads-zero.yaml` under
`tests/e2e/horizon/invalid-cr/` pin that message.

`spec.session` is checked by `ValidateSession`, which the ControlPlane webhook
calls too, on create and on every update. A `nil` block checks nothing, so an
`extraConfig.SESSION_ENGINE` without the block stays admitted. Every
violation is accumulated:

| Condition | Error | Message | Layer |
| --- | --- | --- | --- |
| `backend` is neither `SignedCookies` nor `Cache` | `Unsupported value` at `spec.session.backend` | `supported values: "SignedCookies", "Cache"` | Enum marker; the webhook repeats it |
| `extraConfig` sets `SESSION_ENGINE`, either backend | `Forbidden` at `spec.extraConfig[SESSION_ENGINE]` | `SESSION_ENGINE is managed via spec.session and must not also be set in extraConfig (extraConfig wins the merge, which would silently drop the typed block)` | Webhook-only |
| `backend` is `Cache` and `extraConfig` sets `SESSION_CACHE_ALIAS` | `Forbidden` at `spec.extraConfig[SESSION_CACHE_ALIAS]` | the same message, naming `SESSION_CACHE_ALIAS` | Webhook-only |
| `backend` is `Cache` and `extraConfig` sets `CACHES` | `Forbidden` at `spec.extraConfig[CACHES]` | `CACHES must not be set in extraConfig while spec.session.backend is Cache (the override would drop the "sessions" cache alias that holds the sessions)` | Webhook-only |
| `backend` is `Cache` and `spec.cache.backend` is neither empty nor `django.core.cache.backends.memcached.PyMemcacheCache` | `Invalid` at `spec.session.backend` | `requires the cache backend django.core.cache.backends.memcached.PyMemcacheCache, got "<backend>" (a per-process cache cannot hold a session across uWSGI processes and replicas)` | Webhook-only |

With `backend: SignedCookies`, a `CACHES` or `SESSION_CACHE_ALIAS` override and
any `spec.cache.backend` stay admitted. The renderer runs the same rules
before every render, for a CR that bypassed the webhook: a violation sets
`ConfigReady=False` with reason `ConfigError` and a message that starts
`rendering local_settings.py: spec.session:`, writes no ConfigMap, and leaves
the running pods on theirs.

### ExtraConfig ownership guard

Beyond the rejected settings, the operator tracks the `local_settings.py`
settings it computes in an ownership registry. Overrides in `spec.extraConfig`
are still rendered. An override of an operator-owned setting sets
`ExtraConfigHealthy=False` with reason `OwnedKeysOverridden`; the message
names those settings. With no overrides, the condition is `True` with reason
`NoOwnedKeysOverridden`. The controller emits an
`ExtraConfigOwnedKeyOverride` Warning event when the overridden-setting
message changes: on the first `False` condition and again when the set
changes. Steady reconciles emit no event. The condition does not aggregate
into `Ready`, so explicit overrides do not block rollout.
`OPENSTACK_ENDPOINT_TYPE` and `SECURE_PROXY_SSL_HEADER` are not registered
in the ownership registry, so overrides of these supported escape hatches do
not produce a warning. `SESSION_ENGINE` is reported while `spec.session` is unset, and
`SESSION_CACHE_ALIAS` while it is unset or `SignedCookies`. The message names
the typed session field. For `SESSION_ENGINE` it says that a cache engine set
there keeps the sessions in the `default` alias, whose image-scoped
`KEY_PREFIX` logs every user out on each image change. For
`SESSION_CACHE_ALIAS` it says that the setting takes effect only beside a cache
`SESSION_ENGINE` set in `extraConfig`. The webhook rejects `SESSION_ENGINE`
beside either backend and `SESSION_CACHE_ALIAS` beside `Cache`. Horizon has no
separate events reference page by design; this is
the documentation home for the `ExtraConfigOwnedKeyOverride` event.

## UWSGISpec

Sets how many uWSGI processes the dashboard container runs and how many threads
each process runs. The block holds only the two counts: the keep-alive, harakiri
and buffer settings of the dashboard's uWSGI command are fixed by the operator.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `processes` | `int32` (Minimum=1) | no | unset (`2` at render time) | uWSGI worker processes (`--processes`) |
| `threads` | `int32` (Minimum=1) | no | unset (`4` at render time) | Threads per worker process (`--threads`) |

An unset count resolves when the Deployment is rendered, so a later change of
`DefaultUWSGIProcesses` or `DefaultUWSGIThreads` reaches every Horizon that
never set it. The memory default follows the resolved pair with the rule under
[resource defaults](../keystone/keystone-crd.md#resource-defaults): `912Mi` at
two processes of four threads, `720Mi` at `threads: 1`, `1360Mi` at
`processes: 3`. A `ControlPlane` writes the block from
`spec.sizing.horizon.api.processes` and `.threads`; the `Minimal` profile pins
two processes of one thread.

## WebSSOSpec

Maps onto Horizon's `WEBSSO_*` Django settings. Rendered by the settings
renderer, so operators never hand-write Python literals into `extraConfig`.

The figure shows where these settings act. `keystoneURL` is the address of
hop 2, and hop 8 uses `spec.keystoneEndpoint`.
[The hops of a login](../../guides/end-to-end-sso.md#login-hops) lists all eight.

![A federated login through Horizon in eight numbered hops. Hop 1: the browser opens the login page of Horizon through the Gateway and picks an identity provider, and Horizon answers with a redirect. Hop 2: the browser follows it to the websso path of that provider on the public Keystone URL and passes the dashboard origin. The Service of Keystone sends every request to the federation-proxy container of the Keystone pod on port 5050, which redirects a browser without a session to the identity provider. Hop 3: the browser opens the authorization endpoint of the identity provider, and the user logs in there. Hop 4: the identity provider sends the browser back to /v3/OS-FEDERATION/redirect_uri on the public Keystone URL, with a code. Hop 5: the proxy exchanges the code at the token endpoint of the identity provider, a call that leaves the pod. Hop 6: the proxy passes the request to Keystone on 127.0.0.1:5000 with the claims as request headers, and Keystone answers with a form that carries a token, if the origin is a trusted dashboard. Hop 7: the browser posts that form to the origin, the path /auth/websso/ of Horizon. Hop 8: Horizon validates the token against the cluster-local Keystone URL and starts the session. Hops 1 to 4 and 7 are requests of the browser and use public names; hops 5 and 8 are calls between servers and use names a pod resolves. A SAML backend differs in hops 4 and 5: the browser posts the assertion to the proxy, and no call to the identity provider follows.](../../diagrams/service-federated-login.svg)

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `enabled` | `bool` | no | `false` | Turns the SSO selector on the login page on (`WEBSSO_ENABLED`). When false the remaining fields are inert |
| `choices` | `[]WebSSOChoice` | no | — | Ordered entries of the "Authenticate using" dropdown (`WEBSSO_CHOICES`); order is preserved verbatim. Required (non-empty) when `enabled` is true. The defaulting webhook **prepends** the local-credentials fallback when no choice carries the id `credentials`, which is what stops enabling SSO from locking out non-federated accounts. Max 17 counts the list *after* that prepend — the 16 federated entries `idpMapping` bounds, plus the fallback — so a list that already declares `credentials` may hold 17 entries and one that does not is bounded at 16. Submitting a 17th without the fallback is rejected by the **defaulting** webhook, because mutating admission runs before schema validation and a prepend would otherwise be rejected on a count you never wrote |
| `idpMapping` | `map[string]WebSSOIDPTarget` | no | — | Maps a choice id onto the Keystone identity provider and federation protocol (`WEBSSO_IDP_MAPPING`). A choice with no mapping entry is a local login. Every key must name a declared choice. Max 16 |
| `initialChoice` | `string` | no | `credentials` when enabled with choices | Preselects one of `choices` by id (`WEBSSO_INITIAL_CHOICE`). Must name a declared choice. When WebSSO is enabled and `choices` is non-empty, the webhook sets this to `credentials` if no value is supplied |
| `keystoneURL` | `string` | no | `""` | The **browser-facing** Keystone base URL the SSO redirect is built from (`WEBSSO_KEYSTONE_URL`); matches `^https?://`. It exists because `spec.keystoneEndpoint` is by contract the cluster-local Service URL, consumed server-side — redirecting a browser there would fail to resolve. When empty the setting is omitted and Horizon falls back to `spec.keystoneEndpoint` |

### WebSSOChoice

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | `string` | yes | Submitted as the form's `auth_type` value and referenced by `idpMapping` / `initialChoice`. Matches `^[A-Za-z0-9_.-]+$` (it round-trips through a URL query string) |
| `label` | `string` | yes | Human-readable text rendered for this choice |

### WebSSOIDPTarget

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `identityProvider` | `string` | yes | The Keystone identity-provider id (the backend's effective `identityProviderName`) |
| `protocol` | `string` | yes | The Keystone federation protocol id (e.g. `openid`) |

### Operator-pinned WebSSO settings

Two settings are rendered by the operator and are **not** configurable through
`spec.websso`:

- `WEBSSO_USE_HTTP_REFERER = False`. It defaults to `True` upstream, which makes
  `openstack_auth` validate the returned token against the Keystone URL derived
  from the browser's `Referer`. That value is the external Gateway URL, which
  the Horizon pod cannot use to reach Keystone. With
  `False` it validates against `OPENSTACK_KEYSTONE_URL` instead.
- `SECURE_PROXY_SSL_HEADER = ["HTTP_X_FORWARDED_PROTO", "https"]`, rendered when
  `spec.gateway` is set. A Gateway terminates TLS and forwards plain HTTP, so
  without it Django reports `http://` and the origin it sends Keystone never
  matches an `https://` `trusted_dashboard`. Gating on the Gateway is what makes
  trusting the header safe: Envoy overwrites `X-Forwarded-Proto` on ingress.

## MultiDomainSpec

Configures the login form's domain handling. Horizon only renders the domain
dropdown when `domainDropdown` is true **and** `domainChoices` is non-empty;
with `enabled` alone the form shows a free-text domain field.

Under signed-cookie sessions, a user who logs in to a domain they hold a role
on has no domain-scoped token in the session, which disables identity
operations for them. `openstack_auth` logs this line at ERROR on such a login:

```text
Using signed cookies as SESSION_ENGINE with OPENSTACK_KEYSTONE_MULTIDOMAIN_SUPPORT is enabled. This disables the ability to perform identity operations due to cookie size constraints.
```

`spec.session.backend: Cache` lifts that: the session keeps the token under
`domain_token` (see [Cache sessions](./index.md#cache-sessions)).

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `enabled` | `bool` | no | `false` | Turns on multi-domain login (`OPENSTACK_KEYSTONE_MULTIDOMAIN_SUPPORT`) |
| `defaultDomain` | `string` | no | `Default` when enabled | The domain assumed for users who supply none (`OPENSTACK_KEYSTONE_DEFAULT_DOMAIN`). The webhook sets it to `Default` only when `multiDomain.enabled` is true |
| `domainDropdown` | `bool` | no | `false` | Replaces the free-text domain field with a select populated from `domainChoices` (`OPENSTACK_KEYSTONE_DOMAIN_DROPDOWN`). Requires `enabled` and a non-empty `domainChoices` |
| `domainChoices` | `[]DomainChoice` | no | — | Ordered entries of the domain dropdown (`OPENSTACK_KEYSTONE_DOMAIN_CHOICES`). Rendered only when `domainDropdown` is true. Max 32 |

### DomainChoice

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | yes | The Keystone domain name submitted with the login form |
| `label` | `string` | yes | Human-readable text rendered for this domain |

## SessionSpec

Selects where the dashboard's Django sessions live. The block is optional and
gets no default, so a stored CR without it renders signed-cookie sessions.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `backend` | `string` | yes | `SignedCookies` keeps the whole session in the `sessionid` cookie, signed with `SECRET_KEY` (`SESSION_ENGINE = "django.contrib.sessions.backends.signed_cookies"`), the same module a `nil` block renders. `Cache` renders `SESSION_ENGINE = "django.contrib.sessions.backends.cache"`, `SESSION_CACHE_ALIAS = "sessions"` and the `CACHES["sessions"]` alias described in the `cache` row; it requires the `PyMemcacheCache` cache backend. With `Cache` a failed Memcached read is a logout. Switching the store in either direction logs every user out, repeatedly while old and new pods serve side by side, until the rollout completes |

## Status

| Field | Description |
| --- | --- |
| `conditions` | List-map keyed by `type`; see the [reconciler reference](./horizon-reconciler.md#conditions) for the vocabulary |
| `observedGeneration` | The `.metadata.generation` last reconciled |
| `endpoint` | The dashboard URL: `https://{gateway.hostname}/` when a gateway is set, otherwise the cluster-local Service URL |

While `spec.suspend` is `true`, `conditions` also holds `Suspended=True` with
reason `ReconciliationSuspended`, and the operator removes it once the field is
cleared. `Suspended` is never aggregated into `Ready`, which keeps the value of
the last full pass. See [Suspension](./horizon-reconciler.md#suspension).

## Sub-Resource Naming Convention

Operator-managed sub-resources (Deployment, Service, PodDisruptionBudget,
HorizontalPodAutoscaler, NetworkPolicy, HTTPRoute) use the bare CR name with
no suffix, matching the keystone convention. A Horizon CR named `horizon` in
the `openstack` namespace is therefore reachable in-cluster at
`horizon.openstack.svc.cluster.local:8080`, because the Service DNS name is
the CR name. The immutable settings ConfigMap is the one derived name:
`{name}-config-<content-hash>`.

## Example

```yaml
apiVersion: horizon.openstack.c5c3.io/v1alpha1
kind: Horizon
metadata:
  name: horizon
  namespace: openstack
spec:
  deployment:
    replicas: 3
  image:
    repository: ghcr.io/c5c3/horizon
    tag: "2026.1"
  cache:
    clusterRef:
      name: openstack-memcached
  keystoneEndpoint: http://keystone.openstack.svc.cluster.local:5000/v3
  secretKeyRef:
    name: horizon-secret-key
  gateway:
    parentRef:
      name: openstack-gw
      namespace: envoy-gateway-system
    hostname: horizon.127-0-0-1.nip.io
```
