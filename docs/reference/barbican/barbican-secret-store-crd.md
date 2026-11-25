---
title: BarbicanSecretStore CRD
quadrant: operator
---

# BarbicanSecretStore CRD

Reference documentation for the BarbicanSecretStore Custom Resource Definition.
One CR attaches to a [Barbican](./barbican-crd.md) CR via `spec.barbicanRef` and
describes the backend the secret material itself is written to. Phase 1 ships
`type: OpenBao`, driven by barbican's vault secret-store plugin.

The attachment is inverted: the store points at the Barbican, so a store is
added or replaced without editing the Barbican CR. A dedicated controller owns
the store lifecycle, the AppRole credentials and the per-store conditions, while
the barbican-side sub-reconciler aggregates the attached, credential-ready
stores into the rendered `barbican.conf` and promotes the one marked `isDefault`
to `global_default`. For that controller topology see
[Barbican Reconciler Architecture](./barbican-reconciler.md).

The CRD is generated from
`operators/barbican/api/v1alpha1/barbicansecretstore_types.go`; the webhook
lives in `barbicansecretstore_webhook.go` and the controllers in
`operators/barbican/internal/controller/barbicansecretstore_controller.go` and
`reconcile_secretstores.go`.

## API Group and Version

| Field | Value |
| --- | --- |
| Group | `barbican.openstack.c5c3.io` |
| Version | `v1alpha1` |
| Kind | `BarbicanSecretStore` |
| List Kind | `BarbicanSecretStoreList` |
| Scope | Namespaced |

**Printer columns:** `kubectl get barbicansecretstores` shows Ready
(`.status.conditions[?(@.type=='Ready')].status`), Type (`.spec.type`), Default
(`.spec.isDefault`), Barbican (`.spec.barbicanRef.name`), and Age.

## Example

```yaml
apiVersion: barbican.openstack.c5c3.io/v1alpha1
kind: BarbicanSecretStore
metadata:
  name: openbao-primary
  namespace: openstack
spec:
  barbicanRef:
    name: barbican
  type: OpenBao
  isDefault: true
  openBao:
    instanceRef:
      name: openbao-instance
status:
  conditions:
  - type: CredentialsReady
    status: "True"
    reason: CredentialsAvailable
  - type: ProvisioningReady
    status: "True"
    reason: Provisioned
  - type: ConfigProjected
    status: "True"
    reason: ConfigProjected
  - type: Ready
    status: "True"
    reason: AllReady
```

The `metadata.name` (`openbao-primary`) becomes the store identifier: it is the
suffix of the `[secretstore:openbao-primary]` section barbican reads and one
entry of the `[secretstore] stores_lookup_suffix` list.

## Spec

### BarbicanSecretStoreSpec

Three schema-level CEL rules hold even when the webhook is down: `barbicanRef`
and `type` are immutable (UPDATE transition rules), and the `type`/`openBao`
union rule `(self.type == 'OpenBao') == has(self.openBao)` requires one store
block matching `spec.type` and no other.

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `barbicanRef` | [`BarbicanRefSpec`](#barbicanrefspec) | Yes | — | Names the Barbican CR in the same namespace. **Immutable** (CEL transition rule): re-pointing a store would leave the old deployment with a store nothing manages anymore and race the projection on the new one. Delete and recreate instead. The Barbican need not exist at admission time (GitOps ordering); a dangling reference surfaces as `Ready=False`. |
| `type` | `BarbicanSecretStoreType` | Yes | — | Store plugin; the enum holds one value, `OpenBao`. A brownfield HashiCorp Vault server attaches under the same value: the plugin talks the KV v2 API, which OpenBao and Vault both serve, so the two are interchangeable from barbican's side. **Immutable**, and for a harder reason than `barbicanRef`: material already written through a store cannot be read back through a different plugin. |
| `openBao` | [`*OpenBaoStoreSpec`](#openbaostorespec) | When `type: OpenBao` | — | The OpenBao-backed store. Required when `type` is `OpenBao` and forbidden otherwise (union rule). |
| `isDefault` | `bool` | No | `false` | Marks this store the Barbican global default (`global_default` in its `[secretstore:<name>]` section). **Mutable.** One attached, credential-ready store must carry it and no more than one; the barbican-side sub-reconciler and a sibling-uniqueness webhook both enforce that. |
| `extraOptions` | `map[string]string` | No | — | Free-form `[vault_plugin]` options not covered by the typed fields, keyed by bare option name. The entries merge into the process-global `[vault_plugin]` section shared by every OpenBao store on the same Barbican. `MaxProperties=32`, and a CEL rule bounds each key at 256 and each value at 1024 characters. See the [denylist](#extraoptions-denylist). |

### BarbicanRefSpec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | The referenced Barbican CR's name (`MinLength=1`). |

### SecretNameRefSpec

Unlike `commonv1.SecretRefSpec`, this reference carries no `key` field: the data
keys are fixed by contract, so there is nothing to select.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | The referenced Secret's name (`MinLength=1`). |

### InstanceRefSpec

`InstanceRefSpec` gives the referenced name its own schema type and identifies
its target as the OpenBao instance the operator provisions against.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | The referenced `OpenBaoCluster`'s name (`MinLength=1`). |

### OpenBaoStoreSpec

Two modes are selected by which of `instanceRef` and `server` is set. Managed
mode points at an `OpenBaoCluster`: the operator requests an AppRole secret ID
at runtime and checks that the KV mount exists. The mount, policy and AppRole
role come from the instance's self-init configuration. Brownfield mode points
at an OpenBao or HashiCorp Vault server provisioned outside this operator. The
operator reads the referenced Secrets and renders the configuration, but does
not create a mount, policy, AppRole, or secret material on that server.

The figure shows both modes for the store a ControlPlane projects, which calls
them dedicated and external.

![The two modes of a Barbican secret store, side by side. Dedicated: the c5c3-operator creates an OpenBaoCluster {cp}-barbican-bao and declares its self-init, which provisions the KV mount barbican/, a policy, the AppRole role barbican and a Kubernetes auth role. The barbican-operator logs in to that instance through Kubernetes auth, checks the mount, reads the role ID and mints a secret ID into the Secret {cp}-barbican-store-approle. The API pods of {cp}-barbican read the secret ID from that Secret and the CA from {cp}-barbican-bao-tls-ca, and store their secrets in the instance. External: an OpenBao or Vault server runs outside the control plane, and its KV mount, policy and AppRole are provisioned by hand. A required Secret carries the role ID and secret ID; an optional Secret carries the CA bundle. The barbican-operator reads the credentials and optional CA, logs in with the AppRole and checks its capabilities; it writes nothing to the server. The API pods use the same Secret references. On the kind devstack the OpenBaoCluster openbao-instance stands in for the outside server. In both modes the management OpenBao in shared-services is a separate server that delivers the database credentials of Barbican and no store credential.](../../diagrams/service-barbican-secret-stores.svg)

| Field | Type | Required | Default | Description |
| --- | --- | --- | --- | --- |
| `instanceRef` | [`*InstanceRefSpec`](#instancerefspec) | Managed mode | — | The `OpenBaoCluster` (`openbao.org/v1alpha1`) in this store's namespace to provision against. Everything else is derived from that name by convention: the server URL `https://<instance>.<namespace>.svc:8200`, the CA Secret `<instance>-tls-ca`, and the provisioner ServiceAccount `<instance>-provisioner` the operator mints a bound token for. |
| `server` | [`*OpenBaoServerSpec`](#openbaoserverspec) | Brownfield mode | — | An OpenBao or Vault server provisioned outside this operator. |
| `kvMountpoint` | `string` (MinLength=1) | No | `barbican` | The path the KV v2 engine holding barbican's material is mounted at. Managed stores are pinned to `barbican`; brownfield stores can name any mount their server provides. The defaulting webhook also sets `barbican` when the field is empty. |
| `namespace` | `string` | No | — | Scopes every request to an OpenBao/Vault namespace (the enterprise-style multi-tenancy header). Brownfield only. It also scopes the operator's own login and capability read, since the AppRole lives in that namespace. |

Three further CEL rules shape the block:

| Rule | Message |
| --- | --- |
| `has(self.instanceRef) != has(self.server)` | `exactly one of instanceRef or server must be set` |
| `!has(self.instanceRef) \|\| (self.kvMountpoint == 'barbican' && !has(self.namespace))` | `managed stores (instanceRef) must keep kvMountpoint barbican and leave namespace unset: the self-init contract provisions only the barbican/ mount at the root namespace` |
| `self.kvMountpoint == oldSelf.kvMountpoint` | `kvMountpoint is immutable: the secret material already written under the old mount is not reachable under a new one` |

A fourth, `has(self.instanceRef) == has(oldSelf.instanceRef)`, freezes the mode
itself: switching between a managed instance and a brownfield server re-points
the plugin at a different server entirely. Delete and recreate the store.

### OpenBaoServerSpec

Both Secret references resolve in the store's namespace.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `url` | `string` | Yes | The server's API base URL. `MinLength=1` and pattern `^https://`. TLS is mandatory: the operator's own AppRole login and every secret barbican stores travel this URL, and a plaintext scheme would also make a supplied `caBundleSecretRef` a no-op, leaving a CR that looks TLS-configured and is not. The webhook re-checks the prefix. |
| `caBundleSecretRef` | `*SecretNameRefSpec` | No | The Secret holding the PEM CA bundle that authenticates the server, under the fixed data key `ca.crt`. Omit it when the server's certificate chains to CAs trusted by both the operator and the Barbican pods; the rendered config then omits `ssl_ca_crt_file`, and no bundle is mounted. |
| `credentialsSecretRef` | `SecretNameRefSpec` | Yes | The Secret holding the AppRole credentials barbican authenticates with, under the fixed data keys `role-id` and `secret-id`. The AppRole is created on the server outside this operator, which only reads the Secret. |

**Credentials data-key contract.** Both modes use `role-id` and `secret-id`:
the operator writes them to the generated Secret in managed mode, while
brownfield mode reads them from `credentialsSecretRef`. Managed mode also reads
`ca.crt` from the generated `<instance>-tls-ca` Secret; brownfield mode reads
`ca.crt` only when `caBundleSecretRef` is set. The keys are pinned by contract
and not selectable per CR (the constants live at the top of
`barbicansecretstore_types.go`):

| Data key | Where it goes |
| --- | --- |
| `role-id` | Rendered as `[vault_plugin] approle_role_id` |
| `secret-id` | Injected as the `OS_VAULT_PLUGIN__APPROLE_SECRET_ID` env var, never written to the config file |
| `ca.crt` | Mounted into the API pods when a CA bundle is configured; the mount path is what `[vault_plugin] ssl_ca_crt_file` points at |

## extraOptions Denylist

The validating webhook rejects `extraOptions` keys the projection owns, so the
escape hatch cannot contradict the typed spec. Every key must first match
`^[A-Za-z0-9_]+$` (letters, digits, underscore); vault plugin option names are
snake_case, so that is the full legitimate charset, and the pattern runs before
the exact-match denylist so an embedded newline or a denylist-evading trailing
space cannot slip through. Values carrying a newline or carriage return are
rejected as an INI-injection guard.

| Group | Rejected keys |
| --- | --- |
| Derived from the typed store spec | `vault_url`, `use_ssl`, `ssl_ca_crt_file`, `approle_role_id`, `approle_secret_id`, `root_token_id`, `kv_mountpoint`, `namespace` |
| Structural secret-store wiring | `secret_store_plugin`, `crypto_plugin`, `global_default` |

The renderer consults the same predicate when it merges `extraOptions` into the
plugin section. An exists check alone would only cover the keys the operator
wrote this pass, which leaves the four it never writes (`root_token_id`,
`approle_secret_id`, `crypto_plugin`, and `ssl_ca_crt_file` on a store with no
CA bundle) free to pass through on a CR that reached etcd without the webhook.
`root_token_id` is the one that matters: the plugin prefers a root token over
AppRole authentication, so it would defeat the mount-scoped AppRole the managed
store is built on.

Separately, a store's `metadata.name` becomes its `[secretstore:<name>]` section
suffix, and barbican resolves that suffix against the flat section namespace of
one config file. The webhook therefore rejects a name colliding with a reserved
section: `default` (matched case-insensitively, which covers the upstream
`DEFAULT`), `database`, `keystone_authtoken`, `secretstore`, `vault_plugin`,
`queue`, `oslo_policy`, `oslo_middleware`, and `healthcheck`.

## Read-after-write consistency

An OpenBao server on more than one replica answers reads on its standby nodes,
and a standby that has not applied a write yet answers the read of that secret
with "not found". The Barbican image closes that gap with the storage index
OpenBao returns for a write:

- The vault plugin records the `X-Vault-Index` header of the write response in
  the `vault_index` row of `secret_store_metadata`, next to the `key_id` row it
  already writes. Storing a secret and generating a symmetric key or a key pair
  all record it, and both halves of a key pair carry the index of the second
  write, which covers the first.
- Every read of that secret sends the index back together with
  `X-Vault-Inconsistent: forward-active-node`. A standby that has applied the
  index answers the read itself. One that has not forwards it to the active
  node.
- castellan logs in with the AppRole right before a request whenever its cached
  token is missing or expired. The first request after that login carries the
  login's index in place of the secret's: OpenBao accepts one index per
  request, and the login's is the later one.

The headers need OpenBao 2.7 or newer on the server. The instances this
repository provisions run a 2.7 release: the dedicated one through
`defaultOpenBaoVersion` in
`operators/c5c3/internal/controller/reconcile_barbican_openbao.go`, the kind
proving instance through `spec.version` in
`deploy/bases/devstack/infrastructure/openbao-instance.yaml`. A server that returns no
index gets no `vault_index` row, and its reads carry no header. HashiCorp Vault
Community never returns one, but its standbys forward every request to the
active node, so its reads always see the write. OpenBao before 2.7 answers
reads on its standbys: a store on more than one replica of such a server can
answer a read with HTTP 500 ("Secret payload retrieval failure seen") right
after the write, until the standby has caught up.
[Attach an External OpenBao](../../guides/barbican/attach-external-openbao.md#_1-what-the-server-must-carry)
lists what a multi-node brownfield server needs instead.

Secrets stored before the image carried the index have no `vault_index` row and
are read from whichever node receives the request. An image without it ignores
the row, so rolling the image back needs no data change. An index longer than
the 255 characters of the `value` column, or one that is not printable ASCII
without whitespace, is not recorded, and the API logs a WARNING that names the
key ID. The behaviour comes from a downstream source patch
([Container Images](../ci-cd/container-images.md#barbican)), and
`tests/e2e/c5c3/full-controlplane-keystone` asserts the row after its secret
round trip.

## Default-Store Semantics

One attached, credential-ready store must be marked `isDefault`, and no more
than one. Two gates enforce it:

- **Admission (sibling uniqueness).** When a store under validation sets
  `isDefault`, the webhook lists its namespace siblings (an uncached read),
  filters to the same `spec.barbicanRef.name`, skips self and `Terminating`
  siblings, and rejects if another default already exists. A second rule with
  the same shape rejects a second `OpenBao`-typed sibling whether or not it is
  the default, because the `[vault_plugin]` section is process-global.
- **Reconcile (the counting rule).** The barbican-side sub-reconciler counts the
  credential-ready defaults. Zero or more than one is an invalid projection: it
  sets `SecretStoresReady=False / NoDefaultSecretStore`, re-renders nothing, and
  the config step retains the last-good Secret the live Deployment mounts. More
  than one credential-ready OpenBao store lands on the same path under
  `MultipleOpenBaoStores`.

Replacing the default store re-renders the config Secret: unlike the
Glance backends split, barbican keeps the default marker inside the per-store
section (`global_default`) of the one document, so the content hash changes and
the pods roll.

Deleting a store affects secrets written through it. Barbican resolves each
secret through the `secret_stores` row naming its store; once the
`[secretstore:<name>]` section disappears, those secrets stop resolving. A
local store has no finalizer. A store whose parent targets another cluster has
a remote-children finalizer that deletes its credentials Secret. The webhook
does not validate deletion. The parent re-renders when its remaining stores
form a valid projection. The `SecretStoreDetached` Warning event fires on the
de-projection pass and names the consequence.

### Conditions

The `BarbicanSecretStoreReconciler` is the single writer of this status. The
barbican-side sub-reconciler reads `CredentialsReady` alone (never the aggregate
`Ready`, which also requires `ConfigProjected` and would deadlock, since
`ConfigProjected` only turns True after the projection lands) and writes the
aggregated `SecretStoresReady` condition onto the Barbican CR instead. It counts
`CredentialsReady` only at the store's current generation: a store whose spec
changed since the condition was set holds the whole projection until its
controller has checked the new spec.

The figure draws that order. A store the operator provisions sets
`ProvisioningReady` before step 1, and the step does not read it.
[The handshake](../backend/kubernetes-packages.md#satellite-handshake)
lists the five steps and what differs per kind.

![The handshake between a satellite resource and the service it attaches to, in five numbered steps across two controllers. 1: the satellite controller checks the credentials and sets CredentialsReady on the satellite. 2: the aggregation step of the service controller reads only that condition. 3: it renders one section per satellite that passed into a Secret whose name carries a hash of its content. 4: the pod template of the service's Deployment mounts that Secret, and a new name rolls the pods. 5: the satellite controller finds its section in the mounted Secret and sets ConfigProjected. Ready turns True once both conditions are. An arrow marked never runs from Ready to the aggregation step: reading Ready there would deadlock, because Ready needs ConfigProjected, which needs that step. On a KeystoneIdentityBackend the gate is DomainReady, and ConfigProjected also waits until the rollout has finished.](../../diagrams/service-satellite-handshake.svg)

| Type | Owner | Status | Reason | Meaning |
| --- | --- | --- | --- | --- |
| `CredentialsReady` | BarbicanSecretStore | True | `CredentialsAvailable` | The credentials in hand are accepted by the server: a managed store's minted pair passed a login probe, a brownfield store's referenced pair logged in and holds the `create`, `read`, `update`, `delete`, `list` capabilities on the mount's data path |
| `CredentialsReady` | BarbicanSecretStore | False | `WaitingForCredentials` | The credentials Secret is missing or lacks a non-empty `role-id` or `secret-id`; when a brownfield `caBundleSecretRef` is set, its Secret must also carry a non-empty `ca.crt` |
| `CredentialsReady` | BarbicanSecretStore | False | `InvalidCredentials` | The server rejects the credentials. A managed store attempts a reactive re-mint no more than once every ten minutes; rejections during the cooldown remain reported as invalid. Brownfield credentials must be corrected outside the operator |
| `CredentialsReady` | BarbicanSecretStore | False | `InsufficientCapabilities` | Brownfield only: the referenced AppRole policy does not grant all five capabilities on the probe path |
| `CredentialsReady` | BarbicanSecretStore | False | `OpenBaoUnreachable` | The server did not answer, or the client could not be built |
| `CredentialsReady` | BarbicanSecretStore | False | `WaitingForParent` | No Barbican of the name in `spec.barbicanRef` exists, so which cluster this store's credentials belong on is unknown. The store waits and requeues after 15 seconds rather than minting an AppRole secret ID against the management cluster |
| `CredentialsReady` | BarbicanSecretStore | False | `TargetClusterUnavailable` | The parent Barbican's `spec.targetClusterRef` names a target cluster that is not registered or no longer resolves. The message carries the resolver's error, the store requeues after 15 seconds, and nothing is created on any cluster. See [Target Clusters](../target-clusters.md) |
| `ProvisioningReady` | BarbicanSecretStore | True | `Provisioned` | The referenced `OpenBaoCluster` is Available and carries the `barbican` KV mount and the `barbican` AppRole |
| `ProvisioningReady` | BarbicanSecretStore | False | `InstanceNotFound` | No `OpenBaoCluster` of that name exists in the store's namespace |
| `ProvisioningReady` | BarbicanSecretStore | False | `WaitingForInstance` | The instance is not Available yet, or its provisioner ServiceAccount does not exist |
| `ProvisioningReady` | BarbicanSecretStore | False | `WaitingForInstanceTLS` | The `<instance>-tls-ca` Secret does not carry the `ca.crt` trust bundle yet |
| `ProvisioningReady` | BarbicanSecretStore | False | `InstanceNotProvisioned` | The instance is up but the self-init requests (`barbican_kv`, `approle_auth`, `barbican_approle_role`) did not run: the mount or the AppRole is missing |
| `ProvisioningReady` | BarbicanSecretStore | False | `ProvisioningDenied` | The operator may not mint a bound token for the provisioner ServiceAccount, or OpenBao answered 403. The TokenRequest grant is namespace- and account-scoped by design and is rendered per `rbac.secretStoreNamespaces` key, so an unlisted namespace lands here |
| `ConfigProjected` | BarbicanSecretStore | True | `ConfigProjected` | The parent Barbican Deployment mounts a `barbican.conf` carrying this store's `[secretstore:<name>]` section |
| `ConfigProjected` | BarbicanSecretStore | False | `WaitingForProjection` | The projection has not landed in the Deployment yet |
| `Ready` | BarbicanSecretStore | True | `AllReady` | Every sub-condition of the store's mode is True for its current generation and the pass succeeded |
| `Ready` | BarbicanSecretStore | False | `NotAllReady` | A sub-condition of the mode is missing, not True, or was last observed at an older generation |
| `Ready` | BarbicanSecretStore | False | `ReconcileError` | Every sub-condition of the mode is current and True, but the pass returned an error. The sub-conditions keep their status, and `Ready` returns to True on the next successful pass |
| `SecretStoresReady` | Barbican | True | `AllStoresProjected` | Every credential-ready attached store is projected, with exactly one credential-ready default. Attached stores that are not credential-ready are omitted from this projection. |
| `SecretStoresReady` | Barbican | False | `NoDefaultSecretStore` | Zero or more than one credential-ready store is marked `isDefault`; last-good config is retained |
| `SecretStoresReady` | Barbican | False | `MultipleOpenBaoStores` | More than one credential-ready store is of type `OpenBao`; the reconcile-time backstop for a store that bypassed admission |
| `SecretStoresReady` | Barbican | False | `WaitingForSecretStores` | An attached store's spec changed since its controller last set `CredentialsReady=True`, and the last-good config is retained until it checks the new one; or the default store passed its own credential gate, but its credentials Secret could not be read this pass, or an assembled option carried a control character |

`ProvisioningReady` is managed-mode only. A brownfield store has no instance
this operator provisions, so the condition is removed from the status on every
pass and the aggregate is derived from the remaining two, which keeps a store
that used to name an `instanceRef` from waiting on a condition nothing sets.

**Per-store fault isolation.** When the default store's credentials Secret
cannot be read, or an assembled `[vault_plugin]` value carries a control
character, the barbican-side step keeps the last-good configuration, emits a
`BarbicanSecretStoreSkipped` Warning event on the Barbican CR, and waits for the
store watch. Waiting states return no error or requeue. Updates to a store,
including status transitions, enqueue the parent through the store watch.

## Immutability and Validation Summary

Schema-layer rules (CEL and kubebuilder markers, enforced even when the webhook
is down): the `barbicanRef` and `type` transition rules, the `type`/`openBao`
union, the `OpenBao` type enum, the `instanceRef`/`server` union, the managed
mount-and-namespace pin, the `kvMountpoint` and mode transition rules, the
`^https://` URL pattern, the `MinLength` guards on every reference name, and the
`extraOptions` `MaxProperties` and key/value length bounds.

Webhook rules (defense in depth plus what CEL cannot express): the union
re-checks, the `https://` prefix re-check, the reserved-section collision guard
on `metadata.name`, the `extraOptions` key pattern and denylist, the
INI-injection guard on `extraOptions` values, the single-default sibling check,
and the single-OpenBao-store sibling check. The CRD schema defaults
`kvMountpoint` to `barbican`; the defaulting webhook also fills an empty value
with `barbican`.

`metadata.name` is bounded at 55 characters on create so appending `-approle`
keeps the derived credentials Secret within the webhook's 63-character limit:
`MaxBarbicanSecretStoreNameLength = 63 − len("-approle")`. The create-only
check lets grandfathered stores complete deletion, following the same approach
as the [Barbican CRD](./barbican-crd.md#defaulting-and-validation).

## Chainsaw E2E Tests

The managed flow (an `OpenBaoCluster` in the suite, the generated `-approle`
Secret, and the rendered store section) lives in
`tests/e2e/barbican/secretstore-managed`. That suite forces a proactive
credential refresh by setting
`barbican.c5c3.io/secret-id-minted-at` on the `-approle` Secret to
`2000-01-01T00:00:00Z` and `barbican.c5c3.io/secret-id-ttl-seconds` to `3600`.
This puts the secret ID past two thirds of its lifetime. The local-cluster
fixture's store controller does not watch the credentials Secret, so the suite
sets `e2e.c5c3.io/poke` on the store to enqueue it. Once the Secret carries a
new `secret-id-minted-at` and `CredentialsReady` is `True`, the suite reads
`barbican_operator_secretstore_remints_total{trigger="proactive"}` from the
barbican-operator release. The brownfield flow, where the AppRole
is seeded outside the operator and the store is validate-only, lives in
`tests/e2e/barbican/secretstore-brownfield`. Clearing the default, which keeps
the last-good config, and replacing the store by a new default one, which
re-renders `global_default`, lives in
`tests/e2e/barbican/default-secretstore-switch`. The detach path lives in
`tests/e2e/barbican/deletion-cleanup`. The rejection corpus lives in
`tests/e2e/barbican/invalid-barbicansecretstore-cr` and covers the union rules,
the managed-mode pins, the reserved names, the name bound, the `extraOptions`
guards, the transition rules, and both sibling rules.

## Retained Artefacts

A managed store's AppRole credentials live in a Secret named after the store,
`<store>-approle`, carrying `role-id` and `secret-id` under the contract keys.
With a parent on the management cluster, the operator writes the Secret with a
controller owner reference, so Kubernetes garbage collection reclaims it when
the store is deleted. With a parent that names `spec.targetClusterRef`, the
Secret lives on that cluster, carries ownership labels, and is deleted by the
remote-children finalizer. Deleting a managed store removes its credentials
Secret but leaves the AppRole in place: the self-init contract owns that shared
instance state, and other stores use it.

Two annotations on that Secret record the credential-refresh schedule:

| Annotation | Value |
| --- | --- |
| `barbican.c5c3.io/secret-id-minted-at` | RFC 3339 timestamp of the mint |
| `barbican.c5c3.io/secret-id-ttl-seconds` | The TTL the server returned; `0` means the secret ID does not expire |

These annotations record when the current secret ID was issued. OpenBao returns
a secret ID once and offers no read-back, so the
operator requests a replacement when the recorded TTL passes two thirds of its
lifetime. On other passes, it verifies the credentials in hand with a login
probe. For a brownfield store, the operator reads `role-id` and `secret-id`
from the referenced credentials Secret, plus `ca.crt` when `caBundleSecretRef`
is set. Whoever created those Secrets manages their lifecycle.
