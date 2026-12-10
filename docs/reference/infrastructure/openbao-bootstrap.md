---
title: OpenBao Bootstrap Procedure
quadrant: infrastructure
---

# OpenBao Bootstrap Procedure

Reference documentation for the OpenBao deployment and bootstrap procedure.
OpenBao is deployed as a 3-replica HA Raft cluster via FluxCD HelmRelease
into the `shared-services` namespace, then initialized and configured through
a sequence of idempotent bootstrap scripts. The
scripts provision secret engines, authentication backends, least-privilege policies, and
initial credentials required by downstream services.

## Architecture Overview

OpenBao runs as three Raft peers, `openbao-0` to `openbao-2`, in
`shared-services` and serves TLS from the `openbao-tls` Secret. The figure
shows how secrets leave and enter it.

![Secret flow on the management cluster. OpenBao in shared-services holds a KV engine and a database engine, and the External Secrets Operator moves three kinds of secret. Read: an ExternalSecret copies a value from the KV engine through a secret store into a Secret that pods and Jobs consume. Write-back: a PushSecret copies a Secret an operator wrote through the store into the KV engine. Dynamic: a VaultDynamicSecret generator draws a short-lived MariaDB user from the database engine with a login of its own and no store. A ControlPlane namespace uses the SecretStore openbao-tenant-store, which the c5c3-operator creates and which logs in with the role eso-tenant. The ClusterSecretStore openbao-cluster-store, with the role eso-management, serves standalone service CRs in the openstack namespace.](../../diagrams/secrets-flow.svg)

| Store | Kind | OpenBao login | Serves |
| --- | --- | --- | --- |
| `openbao-cluster-store` | `ClusterSecretStore` (`deploy/bases/eso-store/clustersecretstore.yaml`) | Mount `kubernetes/management`, role `eso-management`, ServiceAccount `external-secrets`, client certificate `eso-openbao-client-tls` | The namespaces `openstack` and `shared-services`: standalone service CRs and the static ExternalSecrets of the kind overlay (`keystone-admin`, `mariadb-root-password`) |
| `openbao-tenant-store` | `SecretStore`, one per ControlPlane namespace, created by `reconcileESOTenantStore` | Mount `kubernetes/management`, role `eso-tenant`, ServiceAccount `eso-tenant-auth`, client certificate `eso-tenant-client-tls` | The ExternalSecrets and PushSecrets of one ControlPlane and its children, such as `{cp}-keystone-admin-credentials` and `{cp}-keystone-db-credentials` in Static mode |

The production stack (`deploy/bases/eso-store/`, included by `deploy/bases/operators/`) ships
**no** ExternalSecret resources — its kustomization renders only
`clustersecretstore.yaml`. The per-ControlPlane admin and database
ExternalSecrets are operator-projected, and the standalone `keystone-admin`,
`mariadb-root-password`, and `keystone-db` ExternalSecrets remain as kind
overlay shims (`deploy/overlays/kind/infrastructure/`).

The `{cp}-keystone-admin-credentials` ExternalSecret is created
**per-ControlPlane** by the c5c3 operator's `reconcileAdminPassword`
sub-reconciler (default `controlplane-keystone-admin-credentials`), reading the
per-ControlPlane remote path `bootstrap/{ns}/{name}-keystone/admin`. Likewise
the `{cp}-keystone-db-credentials` ExternalSecret is **not** a static deploy-time
resource; it is created **per-ControlPlane** by the operator's
`reconcileDBCredentials` sub-reconciler (default
`controlplane-keystone-db-credentials`). In the default Dynamic mode it draws
engine-issued credentials through a `VaultDynamicSecret` generator. In Static
mode it reads the KV path `openstack/keystone/{ns}/{name}/db`. Standalone
Keystone instances (no ControlPlane CR) instead reference a Secret named
`keystone-db`; the **kind overlay** ships a `keystone-db` ExternalSecret pinned
to the default identity's path
(`deploy/bases/devstack/infrastructure/keystone-db-externalsecret.yaml`), while the
production stack ships none.

## Prerequisites

The following must be in place before running the bootstrap scripts:

| Prerequisite | Details |
| --- | --- |
| Kubernetes cluster | Management cluster with `kubectl` access configured |
| FluxCD | source-controller and helm-controller installed |
| cert-manager | Deployed and healthy (CRDs installed, webhook ready) |
| Operators | Flux is ready, `deploy/bases/operators/` is applied, and the required controllers and CRDs are ready |
| Shared OpenBao | `deploy/bases/shared-openbao/` is applied after the TLS resources in `deploy/bases/tls/`; its source and namespace are provided by the operator base |
| Infrastructure manifests | `kubectl apply -k deploy/bases/infrastructure/` completed (includes openbao-tls Certificate) |
| OpenBao pods | The configured replicas are Running in `shared-services`: three in the shared base, one in the development overlays; bootstrap establishes their Ready condition |
| CLI tools | `kubectl`, `jq` available on the operator workstation; `openssl` available inside the OpenBao pod (used for in-pod password generation) |

**Verification commands:**

```bash
# Confirm the configured OpenBao pods are Running
kubectl get pods -n shared-services -l app.kubernetes.io/name=openbao

# Confirm TLS certificate is ready
kubectl get certificate openbao-tls -n shared-services

# Confirm cert-manager ClusterIssuer exists
kubectl get clusterissuer selfsigned-cluster-issuer
```

## Directory Layout

```text
deploy/bases/
  shared-openbao/
    helmrelease.yaml              Shared OpenBao server
    bootstrap/
      kustomization.yaml          Bootstrap script ConfigMap
      common.sh                   Shared helpers
      init-unseal.sh              Initialize and unseal
      setup-secret-engines.sh     Enable KV, PKI and database engines
      setup-auth.sh               Configure Kubernetes and AppRole auth
      setup-policies.sh           Apply policies
      write-bootstrap-secrets.sh  Seed initial credentials
      setup-database-tenant.sh    Onboard a database tenant
      setup-eso-tenant.sh         Onboard an ESO tenant
    policies/                     HCL policies and their ConfigMap generator
  eso-store/
    kustomization.yaml            Shared ClusterSecretStore only
    clustersecretstore.yaml
  tls/                            OpenBao server/client certificates and issuers
  devstack/infrastructure/         Shared development instances and secret shims

deploy/overlays/
  kind/infrastructure/            Local gateway certificates and storage patches
  metal-stack/infrastructure/     Public gateway and lab CA
```

**Note:** `deploy/bases/eso-store/` renders only `clustersecretstore.yaml`;
it supplies no static application ExternalSecrets. The per-ControlPlane
admin and database ExternalSecrets are projected by the c5c3 operator, and the
`keystone-admin`, `mariadb-root-password`, and `keystone-db` ExternalSecrets
live in `deploy/bases/devstack/infrastructure/`, shared by the kind and
metal-stack development overlays.

**Note:** The flat OpenBao path `openstack/keystone/db` is no longer seeded —
Keystone database credentials live at per-control-plane paths
`openstack/keystone/{ns}/{name}/db`, and the production deploy stack ships no
`keystone-db` ExternalSecret. For each ControlPlane CR the c5c3 operator's
`reconcileDBCredentials` sub-reconciler creates an ExternalSecret named
`{controlplane.Name}-keystone-db-credentials` reading that ControlPlane's own
path. For standalone Keystone instances the **kind overlay** additionally ships
a `keystone-db` ExternalSecret pinned to the default identity's path
(`deploy/bases/devstack/infrastructure/keystone-db-externalsecret.yaml`); outside kind a
standalone instance has to create the Secret itself.

## Script Execution Order

The bootstrap scripts **must** be executed in the following order. Each script depends
on the successful completion of the previous step:

![The order the five OpenBao bootstrap scripts run in, each needing what the one before it wrote: init-unseal.sh initializes the Shamir keys and unseals every replica, setup-secret-engines.sh enables the KV v2 and PKI engines, setup-auth.sh configures the Kubernetes auth method and AppRole, setup-policies.sh applies the 20 least-privilege HCL policies, and write-bootstrap-secrets.sh generates and seeds the initial passwords.](../../diagrams/secrets-openbao-bootstrap-order.svg)

**Dependency rationale:**

- `init-unseal.sh` must run first because OpenBao is sealed after initial deployment
  and all subsequent operations require an unsealed vault with a root token.
- `setup-secret-engines.sh` enables the KV v2 engine that `write-bootstrap-secrets.sh`
  writes to, so engines must exist before secrets can be written.
- `setup-auth.sh` creates the auth mounts and roles that `setup-policies.sh` links
  policies to, though technically policies can be written before auth configuration.
- `setup-policies.sh` must run before `write-bootstrap-secrets.sh` to ensure access
  control is in place before credentials are seeded.

## Environment Setup

Scripts that configure OpenBao execute `bao` CLI commands inside the `openbao-0` pod via
`kubectl exec`. The `setup-eso-tenant.sh` script is an exception: it applies Kubernetes
resources and does not call OpenBao. The workstation does not need a direct network
connection to OpenBao.

### Required Environment Variables

| Variable | Required By | Description |
| --- | --- | --- |
| `BAO_TOKEN` | OpenBao scripts that call `bao`, except `init-unseal.sh` | Root token obtained from `init-unseal.sh` output |

The `init-unseal.sh` script does not require `BAO_TOKEN`; it produces the root token
as output. Set `BAO_TOKEN` for subsequent scripts that call `bao`. The
`setup-eso-tenant.sh` script only applies Kubernetes resources and does not require it.

### Internal Script Variables

Scripts that call `bao` set the following variables internally via `kubectl exec`
environment injection:

| Variable | Value | Purpose |
| --- | --- | --- |
| `BAO_ADDR` | `https://127.0.0.1:8200` | OpenBao API address (pod-local loopback) |
| `VAULT_CACERT` | `/openbao/tls/ca.crt` | CA certificate path for TLS verification |
| `VAULT_CLIENT_CERT` | `/openbao/client-tls/tls.crt` | Client certificate the in-pod `bao` CLI presents on every API call. Required because `tls_require_and_verify_client_cert = true` is enabled on the listener; without it the TLS handshake fails before any application-layer auth runs. |
| `VAULT_CLIENT_KEY` | `/openbao/client-tls/tls.key` | Matching private key for `VAULT_CLIENT_CERT`. Both files are mounted from the `openbao-client-tls` Secret at `/openbao/client-tls`. |

Defaults are set in `deploy/bases/shared-openbao/bootstrap/common.sh` and forwarded by every
`bao`-invoking wrapper (`bao_exec`, `bao_exec_stdin` in `common.sh`, the private
`kube_exec` and `kube_exec_stdin` in `init-unseal.sh`, and the
`openbao_kube_exec` readiness probe in `hack/deploy-infra.sh`). The `_stdin` variants
add `kubectl exec -i` so secret material — an unseal share, a policy body — is
piped in instead of passed as an argument, where it would appear both in the API
server's audit log (as a `command=` query parameter) and in
`/proc/<pid>/cmdline` inside the container. Operators wishing to run `bao` from
outside the pod must export both vars to a copy of the client keypair extracted
from the `openbao-client-tls` Secret.

### Running the Full Bootstrap

```bash
# Step 1: Initialize and unseal (produces root token)
cd deploy/bases/shared-openbao/bootstrap
./init-unseal.sh

# Retrieve the root token from the Kubernetes Secret
export BAO_TOKEN=$(kubectl get secret openbao-init-keys -n shared-services \
  -o jsonpath='{.data.init-output}' | base64 -d | jq -r '.root_token')

# Step 2-5: Run remaining scripts in order
./setup-secret-engines.sh
./setup-auth.sh
./setup-policies.sh
./write-bootstrap-secrets.sh
```

> **Note:** For a kind-only walkthrough that uses the same `BAO_TOKEN` extraction to open
> the OpenBao web UI, see
> [Quick Start (Extended) — Step 4b: Open the OpenBao UI](../../quick-start-extended.md#step-4b-openbao-ui)
>. The UI is disabled in the production flux-system overlay.

## Script Reference

### init-unseal.sh

**Purpose:** Initialize OpenBao with Shamir secret sharing and unseal the configured replicas.
The shared deployment defaults to three pods. After its readiness wait,
`hack/deploy-infra.sh` calls this script with `OPENBAO_PODS=openbao-0` for its single replica.

**File:** `deploy/bases/shared-openbao/bootstrap/init-unseal.sh`

| Parameter | Value |
| --- | --- |
| Key shares | 5 |
| Key threshold | 3 |
| Output format | JSON |
| Target pods | `OPENBAO_PODS`, defaults to `openbao-0 openbao-1 openbao-2` |
| Namespace | `shared-services` |

**Behavior:**

1. Checks if OpenBao is already initialized by running `bao status -format=json` on `openbao-0`
   and parsing the `initialized` field from the JSON output.
2. If not initialized: runs `bao operator init -key-shares=5 -key-threshold=3
   -format=json` and stores the full JSON output (containing unseal keys and root
   token) as a Kubernetes Secret `openbao-init-keys` in the `shared-services` namespace.
3. If already initialized: retrieves existing unseal keys from the `openbao-init-keys`
   Secret.
4. Iterates over the configured pods and unseals each
   by providing 3 unseal keys (meeting the threshold).
5. Skips unsealing for pods that are already unsealed.

**Idempotency:** Runs `bao status -format=json` on `openbao-0` (ignoring the exit
code via `|| true`) and uses `jq -e '.initialized == true'` to reliably distinguish
an uninitialized cluster from an initialized-but-sealed one (both return exit code
`2`). If already initialized and unsealed, the script logs a message and exits cleanly.

**Output:** The `openbao-init-keys` Kubernetes Secret contains:

| Key | Description |
| --- | --- |
| `init-output` | Full JSON output from `bao operator init` including `unseal_keys_b64` array and `root_token` |

**Production security:** After bootstrap is complete and the cluster is verified
operational, the `openbao-init-keys` Secret should be exported to secure offline
storage (e.g., hardware security module, air-gapped backup) and deleted from the
cluster. The unseal keys and root token stored in this Secret grant full control
over the vault — leaving them in-cluster increases the blast radius of a
Kubernetes namespace compromise. Re-sealing and unsealing after pod restarts
requires the exported keys, so ensure they are recoverable before deletion.

### setup-secret-engines.sh

**Purpose:** Enable the KV version 2, PKI, and MariaDB `database` secret engines, plus
the Barbican KV v2 mount.

**File:** `deploy/bases/shared-openbao/bootstrap/setup-secret-engines.sh`

**Requires:** `BAO_TOKEN` environment variable.

| Engine | Mount Path | Configuration |
| --- | --- | --- |
| KV v2 | `kv-v2/` | `version=2` |
| PKI | `pki/` | `max-lease-ttl=87600h` (10 years) |
| database | `database/mariadb/` | mount only; per-tenant connections/roles are added later by `setup-database-tenant.sh` |
| KV v2 | `barbican/` | `version=2`, enabled by `enable_barbican_kv`; the mount for Barbican's brownfield deployment, where it attaches to this shared instance instead of a dedicated one |

**Idempotency:** The script reads `bao secrets list -format=json` once, before the
first enable. It skips the enable of each engine whose mount path is already in that
list, with a log message. When the list cannot be read, the script stops before any
enable.

**Database engine:** the `database` engine is only mounted here — no connection or
role is written, because the managed MariaDB instances do not exist at bootstrap
time. Each managed ControlPlane's connection and per-tenant role are provisioned
later by `setup-database-tenant.sh` once its MariaDB is Ready. The engine issues
short-lived, auto-revoked Keystone service-DB credentials at
`database/mariadb/creds/keystone-{namespace}` (keyed on the namespace alone —
one ControlPlane per namespace makes it a unique, collision-free tenant key).

**Barbican mount:** `enable_barbican_kv` enables a second KV v2 engine at `barbican/`,
the path Barbican's `vault_plugin` reads and writes through castellan. It is the
brownfield half of the Barbican secret store: the same mount name, policy name, and
AppRole role name that the proving `OpenBaoCluster` self-initializes on a dedicated
instance, so the two only differ in which instance Barbican points at. Like every other
engine here the enable is guarded by a `bao secrets list` check.

### setup-database-tenant.sh

**Purpose:** Provision the per-tenant `database` engine connection and role for one
managed ControlPlane's per-service DB users: Keystone always, and each
`SERVICE_TENANTS` service when the ControlPlane declares it on the shared managed
database.

**File:** `deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh`

**Requires:** `BAO_TOKEN` environment variable; the tenant's MariaDB must be Ready.

**Usage:** `setup-database-tenant.sh <namespace> <controlplane>`

It resolves each service's MariaDB name, schema list, and root credential from
the live ControlPlane and MariaDB CRs, then writes a connection+role pair for
each configured service. The **Keystone** connection and role are **always**
provisioned, on the schema from
`spec.infrastructure.database.database` (default `keystone`):

| Object | Path |
| --- | --- |
| Connection | `database/mariadb/config/keystone-{namespace}` |
| Role | `database/mariadb/roles/keystone-{namespace}` |

The optional service roles come from the `SERVICE_TENANTS` table in the script, one row
per engine role, as three space-separated fields:

| Field | Meaning |
| --- | --- |
| `<role>` | The first half of the role name `<role>-{namespace}`, and of the auth-role and policy names in `setup-auth.sh` and `deploy/bases/shared-openbao/policies/<role>-db-dynamic.hcl` |
| `<spec-service>` | The `spec.services.<name>` block that gates the role entry |
| `<schemas>` | The comma-separated schema list the role grants on |

Two rules skip a role entry, both keyed on `<spec-service>`: the live ControlPlane
declares no such block, or the block declares a dedicated database
(`spec.services.<spec-service>.dedicatedBackingServices.database`), which is
`Static`-only and has no engine role. A service that owns two engine roles is two
rows gated on the same block, so a skip removes both.

Each optional role entry writes the same pair of objects under its own `<role>`:

| Object | Path |
| --- | --- |
| Connection | `database/mariadb/config/<role>-{namespace}` |
| Role | `database/mariadb/roles/<role>-{namespace}` |

A role's `creation_statements` create one short-lived MySQL user and grant it
`ALL PRIVILEGES` on every schema of the row's list: one `GRANT` per element, in
list order, inside the one `creation_statements` value.
`revocation_statements` drop the user at lease end.

`{namespace}` is that service's own namespace, taken from
`spec.services.<spec-service>.namespace.name` and defaulting to the
ControlPlane's own. Each role entry is keyed and root-resolved in that namespace
independently of Keystone, against the MariaDB named by
`spec.infrastructure.database.clusterRef.name` (default `openstack-db`). The role
names stay in sync with `dbDynamicRoleFor` in
`operators/c5c3/internal/controller/reconcile_dbcredentials.go` for Keystone,
with `singleDBCredentialTarget` in the same file for the five single-database
rows, and with `novaAPIDBDynamicRoleFor` and `novaCellDBDynamicRoleFor` in
`reconcile_nova_dbcredentials.go` for the two Nova rows.

The Keystone connection also admits the database-engine roles the
c5c3-operator writes for the ControlPlane's
[MariaDBDatabase](../c5c3/mariadbdatabase-crd.md) orders. `provision_service_tenant`
takes an optional fifth argument whose value is appended to the connection's
`allowed_roles`; the Keystone call passes `order.{controlplane namespace}.*`, so
the connection reads `allowed_roles=keystone-{namespace},order.{controlplane namespace}.*`.
OpenBao matches each entry as a glob, so one entry admits every order of the
ControlPlane's namespace. The `SERVICE_TENANTS` rows pass nothing and their
connections admit their own role alone. The script never writes an order role
itself. A deployment onboarded before the order kind existed re-runs the script
once before its first database order; until then the operator's role write is
refused.

`default_ttl` (48h) and `max_ttl` (72h) are tunable via `DB_CREDS_DEFAULT_TTL`
/ `DB_CREDS_MAX_TTL`; `default_ttl` stays a full day above the operator's
ExternalSecret refresh interval (24h), so the operator has a wide window to roll
pods onto a fresh credential before the previous, still-in-use lease is revoked:
long enough that a stalled rollout pages on-call before it can become an outage.
Config and role writes are upserts, so re-running is idempotent. OpenBao runs
`creation_statements` only when it issues a credential, so a schema added to an
existing row reaches only the leases issued after the re-run: force a refresh of
the service's DB-credential ExternalSecret (a fresh `force-sync` annotation)
before the operator's db-sync Job needs the new grant.

The figure places the role this script writes in the Dynamic chain and
compares that chain with the Static one.

![Database credentials in two modes. Static: a person writes username and password to an OpenBao KV path, an ExternalSecret copies them through the secret store into the Secret {cp}-{svc}-db-credentials, and MariaDB User and Grant resources create one long-lived SQL user from it. Dynamic: a VaultDynamicSecret generator logs in to OpenBao as the ServiceAccount {svc}-db-creds over a client certificate and draws a user from database/mariadb/creds/{svc}-{ns}, the database engine creates that user in MariaDB for one lease, and a changed credential rolls the Deployment through the db-connection-hash annotation. In both modes the service operator builds the DSN Secret that the pods read. A time strip shows the 24 hour refresh inside the 48 hour default TTL and the 72 hour maximum TTL.](../../diagrams/secrets-db-credentials.svg)

### setup-eso-tenant.sh

**Purpose:** Provision the in-cluster half of a **standalone** (non-ControlPlane)
Keystone/Horizon namespace's per-tenant OpenBao identity: the objects that let
that namespace's ExternalSecrets and PushSecrets reach OpenBao as the
`eso-tenant` role instead of the shared cluster identity. It is the **manual**
onboarding path for standalone CRs; a ControlPlane of **any** mode (Managed or
External) never needs it, because the c5c3 operator provisions the same
ServiceAccount, Certificate, and SecretStore itself and defaults the control
plane onto the store (`reconcileESOTenantStore`). It is the ESO counterpart to
`setup-database-tenant.sh`.

**File:** `deploy/bases/shared-openbao/bootstrap/setup-eso-tenant.sh`

**Requires:** `kubectl` access to the tenant's cluster; cert-manager and the
`openbao-ca-issuer` ClusterIssuer. The script does not call OpenBao. The
`eso-tenant` role and policy are created once at bootstrap by `setup-auth.sh` /
`setup-policies.sh`.

**Usage:** `setup-eso-tenant.sh <namespace>`

It fails loudly when the namespace is absent, then idempotently applies into the
tenant namespace:

| Object | Name | Purpose |
| --- | --- | --- |
| ServiceAccount | `eso-tenant-auth` | the identity the SecretStore presents to OpenBao |
| Certificate (cert-manager) | `eso-tenant-client-tls` | the mTLS client certificate (issued by ClusterIssuer `openbao-ca-issuer`); its Secret carries `tls.crt`/`tls.key` and `ca.crt` |
| SecretStore | `openbao-tenant-store` | the namespaced store selected via `spec.secretStoreRef` |

The SecretStore authenticates as the `eso-tenant` role with the
`eso-tenant-auth` ServiceAccount and sources its client cert, key, and CA from
the `eso-tenant-client-tls` Secret (same namespace). After the SecretStore
reports `Ready`, set the **standalone** Keystone/Horizon CR's
`spec.secretStoreRef` to `{kind: SecretStore, name: openbao-tenant-store}` to
route it through the per-tenant identity. On a cluster bootstrapped before this
feature, re-run `setup-auth.sh` / `setup-policies.sh` first so the `eso-tenant`
role and policy exist — otherwise ESO's pushes 403 and `FernetKeysReady` /
`CredentialKeysReady` degrade. Setting `spec.secretStoreRef` on a
**ControlPlane** selects a self-managed store; without it, the c5c3 operator
configures the per-tenant store. See the
[multi-tenant deployment guide](../../guides/multi-tenant-deployment.md#per-controlplane-secret-stores-and-openbao-identities)
for the full procedure.

### setup-auth.sh

**Purpose:** Configure Kubernetes authentication for 4 cluster contexts and AppRole
authentication for CI/CD pipelines and the Barbican secret store.

**File:** `deploy/bases/shared-openbao/bootstrap/setup-auth.sh`

**Requires:** `BAO_TOKEN` environment variable.

#### Kubernetes Auth Mounts

| Mount Path | Cluster | ESO Role | Bound SA | Bound NS | Policy | TTL | Max TTL |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `kubernetes/management` | Management | `eso-management` | `external-secrets` | `external-secrets` | `eso-management` | 1h | 4h |
| `kubernetes/control-plane` | Control Plane | `eso-control-plane` | `external-secrets` | `external-secrets` | `eso-control-plane` | 1h | 4h |
| `kubernetes/hypervisor` | Hypervisor | `eso-hypervisor` | `external-secrets` | `external-secrets` | `eso-hypervisor` | 1h | 4h |
| `kubernetes/storage` | Storage | `eso-storage` | `external-secrets` | `external-secrets` | `eso-storage` | 1h | 4h |

Each Kubernetes auth mount creates a role named `eso-<cluster>` that binds to the
`external-secrets` service account in the `external-secrets` namespace. The role is
linked to the corresponding `eso-<cluster>` policy.

The management mount additionally carries a `keystone-db`, a `glance-db`, a
`placement-db`, a `neutron-db`, a `cinder-db`, a `nova-api-db`, and a
`nova-cell-db` role, each bound to a fixed per-ControlPlane ServiceAccount
(`keystone-db-creds` / `glance-db-creds` / `placement-db-creds` /
`neutron-db-creds` / `cinder-db-creds` / `nova-api-db-creds` /
`nova-cell-db-creds`, any namespace) and linked to its own dynamic-credential
policy (`keystone-db-dynamic` / `glance-db-dynamic` / `placement-db-dynamic` /
`neutron-db-dynamic` / `cinder-db-dynamic` / `nova-api-db-dynamic` /
`nova-cell-db-dynamic`). The c5c3 operator's per-ControlPlane
`VaultDynamicSecret` generators authenticate with them to read short-lived DB
credentials at `database/mariadb/creds/keystone-{namespace}`,
`database/mariadb/creds/glance-{namespace}`,
`database/mariadb/creds/placement-{namespace}`,
`database/mariadb/creds/neutron-{namespace}`,
`database/mariadb/creds/cinder-{namespace}`,
`database/mariadb/creds/nova-api-{namespace}`, and
`database/mariadb/creds/nova-cell-{namespace}` respectively. All seven roles
bind `namespaces="*"` so any ControlPlane namespace may
authenticate; the fixed SA name is what tells them apart (a `glance-db-creds`
token can never read a Keystone creds path, or vice versa), and cross-tenant
isolation is enforced by each policy, which templates the readable path to the caller's own
`service_account_namespace`. The policy requires an exact match, so a token
minted in one namespace cannot read another namespace's path.

Two further roles serve the [MariaDBDatabase](../c5c3/mariadbdatabase-crd.md)
orders. `order-db` is the generators' role, bound to the `order-db-creds`
ServiceAccount the c5c3-operator projects into a ControlPlane's namespace, in
any namespace, and to the `order-db-dynamic` policy, with 72h tokens for the
reason the table below gives. `c5c3-operator` is the operator's own identity,
bound to its one ServiceAccount in its one namespace (`c5c3-operator` in
`c5c3-system`, overridable with `C5C3_OPERATOR_SERVICE_ACCOUNT` and
`C5C3_OPERATOR_NAMESPACE`) and to the `c5c3-operator` policy. Its token creates
no lease, so its TTL is 15 minutes, and the operator revokes it after each use.
A deployment brought up before the order kind existed re-runs `setup-auth.sh`
and `setup-policies.sh` once before its first database order.

The two Nova roles stay dormant until a ControlPlane projects a Nova: without a
`nova-api-db-creds` or a `nova-cell-db-creds` ServiceAccount nothing
authenticates against them. Their `VaultDynamicSecret` generators are built in
`operators/c5c3/internal/controller/reconcile_nova_dbcredentials.go`, which
derives the two per-tenant engine role names with `novaAPIDBDynamicRoleFor` and
`novaCellDBDynamicRoleFor`. The cell role is called `nova-cell-db`; the shorter
name `nova-db` is unavailable because the per-tenant engine role name is
`<role>-<namespace>` and no role name may be a hyphen-prefix of another (a role
`nova` in namespace `api-x` and a role `nova-api` in namespace `x` would both
flatten to `nova-api-x`).

Unlike the `eso-<cluster>` roles, the `keystone-db`, `glance-db`,
`placement-db`, `neutron-db`, `cinder-db`, `nova-api-db`, and `nova-cell-db`
token TTLs are pinned to the database engine's `max_ttl` (`DB_CREDS_MAX_TTL`,
72h): OpenBao revokes a dynamic-secret lease together with the auth token that
minted it, so the token TTL caps the credential lifetime. With an ESO-style 1h
token, every issued DB credential expired after about one hour, while the
ExternalSecret refreshed every 24h. The ephemeral MySQL user then disappeared
under a running service. The longer-lived
token is bounded by the read-only `keystone-db-dynamic` / `glance-db-dynamic` /
`placement-db-dynamic` / `neutron-db-dynamic` / `cinder-db-dynamic` /
`nova-api-db-dynamic` / `nova-cell-db-dynamic` policy.

| Mount Path | Role | Bound SA | Bound NS | Policy | TTL | Max TTL |
| --- | --- | --- | --- | --- | --- | --- |
| `kubernetes/management` | `keystone-db` | `keystone-db-creds` | `*` | `keystone-db-dynamic` | 72h | 72h |
| `kubernetes/management` | `glance-db` | `glance-db-creds` | `*` | `glance-db-dynamic` | 72h | 72h |
| `kubernetes/management` | `placement-db` | `placement-db-creds` | `*` | `placement-db-dynamic` | 72h | 72h |
| `kubernetes/management` | `neutron-db` | `neutron-db-creds` | `*` | `neutron-db-dynamic` | 72h | 72h |
| `kubernetes/management` | `cinder-db` | `cinder-db-creds` | `*` | `cinder-db-dynamic` | 72h | 72h |
| `kubernetes/management` | `nova-api-db` | `nova-api-db-creds` | `*` | `nova-api-db-dynamic` | 72h | 72h |
| `kubernetes/management` | `nova-cell-db` | `nova-cell-db-creds` | `*` | `nova-cell-db-dynamic` | 72h | 72h |
| `kubernetes/management` | `order-db` | `order-db-creds` | `*` | `order-db-dynamic` | 72h | 72h |
| `kubernetes/management` | `c5c3-operator` | `c5c3-operator` | `c5c3-system` | `c5c3-operator` | 15m | 15m |
| `kubernetes/management` | `eso-tenant` | `eso-tenant-auth` | `*` | `eso-tenant` | 1h | 4h |
| `kubernetes/management` | `push-ceph-keys` | `ceph-keys-push` | `rook-ceph` | `push-ceph-keys` | 1h | 4h |
| `kubernetes/management` | `read-ceph-keys` | `ceph-keys-read` | `openstack` | `read-ceph-keys` | 1h | 4h |
| `kubernetes/storage` | `push-ceph-keys` | `ceph-keys-push` | `rook-ceph` | `push-ceph-keys` | 1h | 4h |
| `kubernetes/hypervisor` | `read-ceph-client-cinder` | `ceph-keys-read` | `openstack` | `read-ceph-client-cinder` | 1h | 4h |

The management mount also carries an `eso-tenant` role — the per-ControlPlane
ESO identity a namespaced `SecretStore` (created per tenant by
`setup-eso-tenant.sh`) authenticates with. Like `keystone-db` it binds
`namespaces="*"` with a fixed SA name (`eso-tenant-auth`); the cross-tenant
boundary is enforced by the `eso-tenant` policy, which templates every readable
and writable path to the caller's own `service_account_namespace`, so a tenant
token confined by it can only reach its own namespace's Keystone key and
bootstrap material. `token_max_ttl=4h` caps renewal so a leaked tenant token
cannot be renewed indefinitely.

The `push-ceph-keys` and `read-ceph-keys` roles on `kubernetes/management`
carry the Ceph key hand-off of the metal-stack lab
([Lab Ceph](./infrastructure-manifests.md#lab-ceph)). The PushSecrets in
`rook-ceph` authenticate as `ceph-keys-push` and write the client keys Rook
generates to `kv-v2/data/ceph/client-cinder` and
`kv-v2/data/ceph/client-cinder-backup`; the ExternalSecrets in `openstack`
authenticate as `ceph-keys-read` and read them back. Each role binds one
ServiceAccount in one namespace. The read role binds `openstack` and not `*`:
the Ceph paths are not namespace-templated, so a wildcard would give every
tenant namespace every Ceph key. Both roles are written on every bootstrap and
stay unused on a cluster without the lab's Ceph overlay.

Two more roles serve a site that runs Ceph or the hypervisors in a cluster of
their own. The `push-ceph-keys` role on `kubernetes/storage` binds the same
ServiceAccount, namespace and policy as the management role of that name, so
`deploy/overlays/metal-stack/ceph/cluster/keys-push.yaml` works on a separate
storage cluster with another `server` and `mountPath: kubernetes/storage`. The
`read-ceph-client-cinder` role on `kubernetes/hypervisor` reads
`kv-v2/data/ceph/client-cinder` alone, the key libvirt defines its Ceph secret
from. A store on the hypervisor cluster uses `mountPath: kubernetes/hypervisor`,
`role: read-ceph-client-cinder` and the ServiceAccount `ceph-keys-read` in
`openstack`. The bootstrap does not know these clusters, so the site supplies
the rest: `auth/kubernetes/<mount>/config` with the API server and CA of each
cluster, a store `server` that the cluster reaches, and a client certificate of
`openbao-ca` for each store.

**Note:** The management cluster mount is fully configured. The script explicitly writes
`auth/kubernetes/management/config` with the in-cluster Kubernetes API endpoint and CA
certificate. This requires the OpenBao service account to have the `system:auth-delegator`
ClusterRole (created by the Helm chart when `server.authDelegator.enabled=true`, the
default). The control-plane, hypervisor, and storage cluster mounts have roles created but
their Kubernetes host and CA configuration is deferred until those clusters are provisioned.

#### AppRole Auth

| Mount Path | Role | Policy | Token TTL | Max TTL | Secret ID TTL |
| --- | --- | --- | --- | --- | --- |
| `approle/` | `provisioner` | `ci-cd-provisioner` | 1h | 4h | `8760h` (1 year) |
| `approle/` | `barbican` | `barbican-secretstore` | 1h | 4h | `720h` (30 days) |

The `barbican` role is the identity Barbican's `vault_plugin` logs in with on the
brownfield deployment. Minting a secret ID stays out of bootstrap: for a managed deployment that
is runtime work owned by the barbican-operator, and the brownfield e2e mints one at test
time with the root-token `bao` exec it already has.

A secret ID carries no use count and no CIDR bound, so `secret_id_ttl` is the only thing
that bounds a leaked one. The `barbican` role uses a 30-day TTL; the older
`provisioner` role uses one year. The 30-day TTL matches the `barbican` role of the proving instance
([OpenBao Proving Instance](./infrastructure-manifests.md#openbao-proving-instance)).

**Managed secret-ID rotation.** The `BarbicanSecretStore` controller generates
the initial secret ID and records its issue time and TTL on the credentials
Secret. For a finite TTL, it generates a replacement when the current ID reaches
two-thirds of its lifetime. With the `barbican` role's 720-hour TTL, that is
about 20 days. The controller also probes the credentials and can generate a
replacement after OpenBao rejects them, subject to a 10-minute cooldown. Updating
the Secret changes the Barbican pod-template digest, so the operator rolls API
pods to load the new ID. Operators do not need to restart those pods by hand.

This automation applies to a managed store that names an `OpenBaoCluster`.
External-server mode is read-only: rotate the AppRole secret ID on that server
and update the referenced credentials Secret yourself. See
[Attach an External OpenBao to Barbican](../../guides/barbican/attach-external-openbao.md#_2-credentials-and-optional-ca-bundle)
for the external credential contract and replacement procedure.

`secret_id_num_uses` is left unset on the role. castellan's Vault key manager
re-logs in whenever its cached token ages out (`token_ttl` is 1h), so a use cap could
expire the credential during an operation without limiting its lifetime.

**Idempotency:** The script reads `bao auth list -format=json` once, before the first
enable. It skips the enable of each auth method whose mount path is already in that
list. When the list cannot be read, the script stops before any enable. Role creation
uses `bao write` which is an upsert operation (creates or updates).

### setup-policies.sh

**Purpose:** Apply all HCL access control policies from the `policies/` directory.

**File:** `deploy/bases/shared-openbao/bootstrap/setup-policies.sh`

**Requires:** `BAO_TOKEN` environment variable.

The script iterates over all `.hcl` files in `deploy/bases/shared-openbao/policies/` and applies
each one via `bao policy write <name> -` (reading from stdin). The policy name is
derived from the filename without the `.hcl` extension. Because the loop globs
`*.hcl`, adding a new policy file (such as `eso-tenant.hcl`) needs no script
change. The `KUBERNETES_MANAGEMENT_ACCESSOR` placeholder in the templated
policies is substituted with the live `kubernetes/management` auth-mount accessor
at apply time.

Eight policies are **namespace-templated**, so one policy backs every tenant while
confining each token to its own namespace:

- `keystone-db-dynamic` — read on the caller's own dynamic Keystone DB-credential path.
- `glance-db-dynamic` — read on the caller's own dynamic Glance DB-credential path.
- `placement-db-dynamic` — read on the caller's own dynamic Placement DB-credential path.
- `neutron-db-dynamic` — read on the caller's own dynamic Neutron DB-credential path.
- `cinder-db-dynamic` — read on the caller's own dynamic Cinder DB-credential path.
- `nova-api-db-dynamic` — read on the caller's own dynamic Nova API DB-credential path.
- `nova-cell-db-dynamic` — read on the caller's own dynamic Nova cell DB-credential path.
- `eso-tenant` — the per-ControlPlane ESO identity and the **sole write path**
  for per-ControlPlane Keystone key material: read on the caller's own
  `openstack/keystone/{ns}/*` and `bootstrap/{ns}/*` subtrees, and
  create/update/read/delete on that namespace's fernet-keys, credential-keys,
  admin bootstrap, admin application-credential, and service-account backup
  paths. Every path is scoped to the caller's own `service_account_namespace`,
  so a tenant token cannot touch another tenant's Keystone key material. It
  grants **no** `infrastructure/*` access — the static
  infrastructure ExternalSecrets stay on the shared cluster store.

**Idempotency:** `bao policy write` is an upsert operation: it creates a new policy
or overwrites an existing one with the same name. Re-running with the same policy
content is inherently idempotent.

### write-bootstrap-secrets.sh

**Purpose:** Generate cryptographically secure passwords and seed initial credentials
into the KV v2 secret engine.

**File:** `deploy/bases/shared-openbao/bootstrap/write-bootstrap-secrets.sh`

**Requires:** `BAO_TOKEN` environment variable.

| KV v2 Path | Secret Keys | Description |
| --- | --- | --- |
| `kv-v2/bootstrap/<namespace>/<keystone>/admin` | `password` | Keystone admin user password, scoped per **Managed-mode** ControlPlane. One entry per `KORC_CONTROLPLANES` identity; the default `openstack/controlplane` seeds `kv-v2/bootstrap/openstack/controlplane-keystone/admin`. |
| `kv-v2/bootstrap/<namespace>/<horizon>/secret-key` | `secret-key` | Horizon Django `SECRET_KEY`, scoped per **Managed-mode** ControlPlane. One entry per `KORC_CONTROLPLANES` identity; the default seeds `kv-v2/bootstrap/openstack/controlplane-horizon/secret-key`, read by the development `horizon-secret-key` ExternalSecret. |
| `kv-v2/infrastructure/mariadb` | `root-password` | MariaDB root password |
| `kv-v2/bootstrap/openstack/garage/admin-token` | `token` | Garage Admin API token — the operator authenticates to Garage's Admin API with it. Read by the development `garage-admin-token` ExternalSecret in `shared-services` (`GarageCluster.spec.admin.adminTokenSecretRef`). Seeded unconditionally (Garage is base infrastructure, not per-ControlPlane). The `openstack` path segment names the consuming tenant, not the workload's namespace: Garage itself runs in `shared-services`. |
| `kv-v2/bootstrap/openstack/garage/s3-credentials` | `access-key-id`, `secret-access-key` | Garage S3 key pair, **imported** by the `GarageKey` (not minted by the operator). `access-key-id` is `GK`-prefixed (`@generate-gk`), as Garage requires. Read by two development `garage-s3-credentials` ExternalSecrets on this one path: the copy in `shared-services` feeds the `GarageKey` import, the copy in `openstack` serves the Glance consumers, which resolve `credentialsSecretRef` in their own namespace. |
| `kv-v2/bootstrap/openstack/openbao-instance/unseal-key` | `key` | Static unseal key of the proving `OpenBaoCluster` (development only). Seeded unconditionally and **never rotated**: `write_secret_if_missing` guards the seed side and the consuming ExternalSecret's `refreshPolicy: CreatedOnce` guards the other, because a static seal whose key material changes seals the instance permanently. |
| `kv-v2/openstack/keystone/openstack/standalone/db` | `username`, `password` | Static Keystone DB credential for **standalone** (non-ControlPlane) Keystone demos only (username is `keystone`), read by the development `keystone-db` ExternalSecret. Brownfield-only. |

**Mode note:** `KORC_CONTROLPLANES` lists **Managed-mode** ControlPlane
identities only. An **External-mode** ControlPlane
(`spec.services.keystone.mode: External`) is **never** seeded here — its admin
password is owned out-of-band in the user-supplied `passwordSecretRef` Secret, the
c5c3 operator's `reconcileAdminPassword` short-circuits without reading any
bootstrap path, and `services.horizon` is rejected in External mode. Listing an
External identity would write a generated admin password that nothing reads. See
[OpenBao paths per ControlPlane mode](#openbao-paths-per-controlplane-mode).

**Retired (#439):** the stage-(a) per-ControlPlane static DB seed
`kv-v2/openstack/keystone/{ns}/{name}/db` is **no longer written**. Managed-mode
ControlPlanes now draw short-lived, engine-issued credentials from the MariaDB
`database` engine (`database/mariadb/creds/keystone-{ns}`), so no long-lived
static DB password is seeded at rest. The script seeds only the standalone
database credential above.

**Password generation:** Each password is generated **inside the OpenBao pod** using
`openssl rand -base64 32` via `sh -c` within `kubectl exec`, producing a 32-byte
(256-bit) cryptographically secure random value encoded as base64 (44 characters).
Generating passwords inside the pod prevents cleartext passwords from appearing in
host `/proc/<pid>/cmdline` process argument lists.

**Generated-value markers:** A key whose value is the marker `@generate` is replaced
with a freshly generated random value in-pod (as above). The `@generate-gk` marker is a
variant for Garage S3 access-key IDs: it emits the literal prefix `GK` followed by 24 hex
characters (12 random bytes), the format Garage's key import requires. Both markers keep
the cleartext off the host process argument list.

**Security:** Generated passwords are never echoed to stdout or stderr and never
appear as command-line arguments visible to host process listings. The script
outputs only status messages (e.g., `Writing kv-v2/bootstrap/openstack/controlplane-keystone/admin...` or
`Skipping kv-v2/bootstrap/openstack/controlplane-keystone/admin (already exists)`).

**Idempotency:** Before writing each secret, the script checks `bao kv get` for the
path. If the secret already exists, the write is skipped to prevent overwriting
existing credentials. Overwriting would create a mismatch between
the credentials stored in OpenBao and those already provisioned to consuming services.
The script writes only when `bao` reports the path missing (`No value found at`). A
read that fails for any other reason, such as a dropped `kubectl exec` or an OpenBao
error, says nothing about the path. The script retries it twice, 2 seconds apart, and
on a third failure logs the error and exits 1.

**ESO PushSecret adoption marker:** After seeding, the script writes
`custom_metadata.managed-by=external-secrets` on the per-ControlPlane admin
paths via `bao kv metadata put`. ESO refuses to push to a pre-existing secret
whose metadata lacks this marker (it fails with "secret not managed by
external-secrets"), so without this marker the scheduled admin-password rotation
backup PushSecret (per-CR RemoteKey `bootstrap/{namespace}/{keystone}/admin`)
could never mirror a rotated password back into OpenBao. The metadata update runs
on every run. This also adopts paths a prior deploy created without the
marker — and `bao kv metadata put` touches only metadata, leaving the stored
password versions untouched.

## HCL Access Control Policies

Twenty-one HCL policies enforce least-privilege access for each consumer type. All policy
paths under the KV v2 engine include the `data/` prefix, which is required by the
OpenBao/Vault KV v2 API for read and write operations.

### ESO Policies (Read-Only)

These policies grant the External Secrets Operator read-only access to pull secrets
from OpenBao into Kubernetes Secrets.

| Policy | Paths | Capabilities |
| --- | --- | --- |
| `eso-management` | `kv-v2/data/bootstrap/*`, `kv-v2/data/infrastructure/*` | `read` |
| `eso-control-plane` | `kv-v2/data/bootstrap/*`, `kv-v2/data/infrastructure/*`, `kv-v2/data/ceph/*` | `read` |
| `eso-hypervisor` | `kv-v2/data/openstack/nova/compute-*` | `read` |
| `eso-storage` | `kv-v2/data/ceph/*` | `read` |

**Note:** All four ESO policies are read-only. The Ceph keys move through roles
that bind one ServiceAccount each. `push-ceph-keys` pushes them, on
`kubernetes/management` in the lab and on `kubernetes/storage` from a separate
storage cluster. `read-ceph-keys` reads them on `kubernetes/management`, and a
separate hypervisor cluster reads the cinder key as `read-ceph-client-cinder` on
`kubernetes/hypervisor` (see [Kubernetes Auth Mounts](#kubernetes-auth-mounts)).
A namespace that may use the shared ESO store of a cluster therefore cannot
overwrite a Ceph key.

**Note:** A deployment bootstrapped at an earlier revision re-runs
`setup-auth.sh` and `setup-policies.sh`, as in
[Running the Full Bootstrap](#running-the-full-bootstrap), to add the two roles
and the `read-ceph-client-cinder` policy and to narrow `eso-storage` and
`eso-hypervisor`, with two moves between the two scripts:

1. Re-run `setup-auth.sh` alone. It writes the `push-ceph-keys` role on
   `kubernetes/storage` and the `read-ceph-client-cinder` role on
   `kubernetes/hypervisor` and changes no policy. Then write the new
   `read-ceph-client-cinder` policy alone, which narrows no existing policy:

   ```bash
   policies="$(mktemp -d)"
   cp ../policies/read-ceph-client-cinder.hcl "${policies}"
   POLICIES_DIR="${policies}" ./setup-policies.sh
   ```

2. Move a writer that writes below `kv-v2/data/ceph/` with an `eso-storage`
   token (the KV API without ESO) to the `push-ceph-keys` role on
   `kubernetes/storage` and the ServiceAccount `ceph-keys-push` in `rook-ceph`.
   `setup-policies.sh` has written the `push-ceph-keys` policy since its first
   revision, so the moved writer writes again before step 4.
3. Move a reader of the `client.nova` key on a hypervisor cluster. No role
   replaces the read of `kv-v2/data/ceph/client-nova` that `eso-hypervisor`
   grants up to step 4, because `read-ceph-client-cinder` reads
   `kv-v2/data/ceph/client-cinder` alone. Read the cinder key through a store as
   in [Kubernetes Auth Mounts](#kubernetes-auth-mounts), with
   `key: ceph/client-cinder` in the ExternalSecret. Once its Secret has synced,
   switch libvirt to `client.cinder`, as
   `deploy/overlays/metal-stack/hypervisor/libvirt-configmap.yaml` sets it up
   in the lab. There `client.cinder` reaches the `volumes` pool alone, so a site
   whose hypervisors use `client.nova` for ephemeral RBD disks first grants
   `client.cinder` the caps on the pool of those disks
   (`[libvirt] images_rbd_pool`) and sets `rbd_user` to `cinder` and
   `rbd_secret_uuid` to the UUID of the `client.cinder` secret in the
   `[libvirt]` section of nova.conf. Define that secret under a new UUID, and
   keep the old secret with the `client.nova` key defined on every hypervisor
   until every attachment has been refreshed and every server with an
   ephemeral RBD disk has been hard-rebooted or cold-migrated. Nova reuses the
   UUID stored in each attachment's connection_info, and a live migration keeps
   the UUID and user of a server's ephemeral RBD disks. A running server keeps
   the key its QEMU started with, so a wrong libvirt secret breaks it only at
   its next restart or live migration.
4. Re-run `setup-policies.sh`. Both scripts upsert, and OpenBao evaluates a
   policy by name on each request, so the tokens already issued lose the old
   grants without a restart of external-secrets. From then on an `eso-storage`
   token gets 403 on a write below `kv-v2/data/ceph/`, and an `eso-hypervisor`
   token gets 403 on `kv-v2/data/ceph/client-nova`.

An ExternalSecret that still reads the `client.nova` key through the
`eso-hypervisor` store reports `SecretSyncedError` after step 4, and its Secret
keeps the last key it synced, so a rotation of `client.nova` no longer reaches
the hypervisors.

The scripts delete nothing, so a re-run at the earlier revision restores both
ESO policies and leaves the two roles and `read-ceph-client-cinder` in OpenBao.

### Operational Policies

| Policy | Paths | Capabilities | Purpose |
| --- | --- | --- | --- |
| `eso-tenant` | `kv-v2/{data,metadata}/openstack/keystone/{ns}/…` (fernet-keys, credential-keys, admin app-credential, service-accounts), `kv-v2/{data,metadata}/openstack/rabbitmq/{ns}/+/credentials` and `kv-v2/{data,metadata}/bootstrap/{ns}/…/admin`, plus `read` on `kv-v2/data/openstack/keystone/{ns}/*` and `kv-v2/data/bootstrap/{ns}/*` | `create`, `update`, `read`, `delete` | Per-tenant **sole write path** for per-ControlPlane Keystone key material (fernet/credential-key backups, admin bootstrap, admin Application Credential, service-account passwords) and the broker credentials of `RabbitMQVhost` orders. Every path is namespace-templated to the caller's own `service_account_namespace` (bound to the `eso-tenant` role), so a tenant token cannot reach another tenant's key material. |
| `push-ceph-keys` | `kv-v2/data/ceph/*`, `kv-v2/metadata/ceph/*` | `create`, `update`, `read` | PushSecret for Ceph client keys, bound to the `push-ceph-keys` role on `kubernetes/management` and on `kubernetes/storage`. ESO writes and reads the custom metadata of every KV v2 secret it pushes, so the push needs the metadata path too. |
| `read-ceph-keys` | `kv-v2/data/ceph/*` | `read` | ExternalSecret read of the Ceph client keys, bound to the `read-ceph-keys` role (ServiceAccount `ceph-keys-read` in `openstack`) |
| `read-ceph-client-cinder` | `kv-v2/data/ceph/client-cinder` | `read` | ExternalSecret read of the cinder client key on a separate hypervisor cluster, bound to the `read-ceph-client-cinder` role on `kubernetes/hypervisor` (ServiceAccount `ceph-keys-read` in `openstack`) |
| `ci-cd-provisioner` | `kv-v2/data/*` (create/update/read), `kv-v2/metadata/*` (read/list) | `create`, `update`, `read`, `list` | CI/CD pipeline secret provisioning |
| `pki-issuer` | `pki/issue/*`, `pki/sign/*` | `create`, `update` | cert-manager PKI certificate issuing |
| `barbican-secretstore` | `barbican/data/*` (plus `barbican/metadata/*` without `delete`) | `create`, `read`, `update`, `delete`, `list` | Barbican's secret store on the shared instance, bound to the `barbican` AppRole role. The consumer is Barbican's `vault_plugin` via castellan, which speaks the Vault-compatible HTTP API that OpenBao keeps compatible. No `delete` on `metadata/`: in KV v2 that verb permanently destroys every version of a secret, the only in-store recovery path tenant key material has, while castellan deletes through `data/*` where the delete is a recoverable soft delete. Same grants as the `barbican-secretstore` policy the proving `OpenBaoCluster` self-initializes. |
| `keystone-db-dynamic` | <code v-pre>database/mariadb/creds/keystone-{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}</code> | `read` | Per-tenant dynamic Keystone DB credential reads (bound to the `keystone-db` role). The path is scoped by ACL identity templating to the caller's own service-account namespace (exact match, no wildcard), so a token minted in one namespace cannot read another tenant's creds path. Read-only: a dynamic engine has no static password to push, so the deferred `push-keystone-db.hcl` is unnecessary and not created (#439). |
| `glance-db-dynamic` | <code v-pre>database/mariadb/creds/glance-{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}</code> | `read` | Per-tenant dynamic Glance DB credential reads (bound to the `glance-db` role) — the Glance analogue of `keystone-db-dynamic`, and fully keystone-independent. The path is scoped by ACL identity templating to the caller's own service-account namespace (exact match, no wildcard), so a token minted in one namespace cannot read another tenant's creds path. Read-only: a dynamic engine has no static password to push. |
| `placement-db-dynamic` | <code v-pre>database/mariadb/creds/placement-{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}</code> | `read` | Per-tenant dynamic Placement DB credential reads (bound to the `placement-db` role), on the same terms as the Glance policy. The path is scoped by ACL identity templating to the caller's own service-account namespace (exact match, no wildcard). The `placement-db-creds` SA name is what keeps a Placement generator off a Keystone creds path when both services share a namespace. Read-only: a dynamic engine has no static password to push. |
| `neutron-db-dynamic` | <code v-pre>database/mariadb/creds/neutron-{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}</code> | `read` | Per-tenant dynamic Neutron DB credential reads (bound to the `neutron-db` role), on the same terms as the Placement policy. The path is scoped by ACL identity templating to the caller's own service-account namespace (exact match, no wildcard). The `neutron-db-creds` SA name is what keeps a Neutron generator off a Keystone creds path when both services share a namespace. Read-only: a dynamic engine has no static password to push. |
| `cinder-db-dynamic` | <code v-pre>database/mariadb/creds/cinder-{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}</code> | `read` | Per-tenant dynamic Cinder DB credential reads (bound to the `cinder-db` role), on the same terms as the Neutron policy. The path is scoped by ACL identity templating to the caller's own service-account namespace (exact match, no wildcard). The `cinder-db-creds` SA name is what keeps a Cinder generator off a Keystone or a Neutron creds path when those services share a namespace. Read-only: a dynamic engine has no static password to push. |
| `nova-api-db-dynamic` | <code v-pre>database/mariadb/creds/nova-api-{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}</code> | `read` | Per-tenant dynamic Nova API DB credential reads (bound to the `nova-api-db` role), on the same terms as the Cinder policy. The path is scoped by ACL identity templating to the caller's own service-account namespace (exact match, no wildcard). The `nova-api-db-creds` SA name is what keeps the Nova API generator off the cell creds path, and off every other service's path, when those services share a namespace. Read-only: a dynamic engine has no static password to push. |
| `nova-cell-db-dynamic` | <code v-pre>database/mariadb/creds/nova-cell-{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}</code> | `read` | Per-tenant dynamic Nova cell DB credential reads (bound to the `nova-cell-db` role), covering the cell database and its `nova_cell0` schema on the same terms as the Nova API policy. The `nova-cell-db-creds` SA name keeps the cell generator off the API creds path, and the role name `nova-cell` is prefix-free against `nova-api`, so the two creds paths never coincide in any namespace. Read-only: a dynamic engine has no static password to push. |
| `order-db-dynamic` | <code v-pre>database/mariadb/creds/order.{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}.*</code> | `read` | Dynamic credential reads of the [MariaDBDatabase](../c5c3/mariadbdatabase-crd.md) orders (bound to the `order-db` role). The operator names each order role `order.{controlplane namespace}.{order}`, with dots as the separators: a namespace cannot contain a dot, so the templated segment matches the caller's own namespace and no namespace that merely starts with it. Read-only. |
| `c5c3-operator` | `database/mariadb/roles/order.*`, `sys/leases/revoke-prefix/database/mariadb/creds/order.*` | `create`, `read`, `update`, `delete` on the roles; `update`, `sudo` on the revocation | The c5c3-operator's own identity (bound to the `c5c3-operator` role). It writes and deletes the order roles and revokes their leases on an order's teardown; `revoke-prefix` is root-protected and needs `sudo`. Nothing under `database/mariadb/config` is granted, so the MariaDB root password stays with `setup-database-tenant.sh`. |

**Note:** `ci-cd-provisioner` intentionally lacks `delete` capability. The CI/CD
pipeline can create, update, and read secrets but cannot delete them, preventing
accidental secret removal during automated deployments.

**Note:** `push-ceph-keys` and `eso-tenant` include `read` capability
so that ESO's PushSecret controller can check the current remote value during
reconciliation and only write when the secret has actually changed.

**Note:** `eso-tenant` carries the per-ControlPlane grants for the c5c3
operator's admin Application Credential
(`kv-v2/{data,metadata}/openstack/keystone/{ns}/+/admin/app-credential`), its
declarative service-account passwords
(`kv-v2/{data,metadata}/openstack/keystone/{ns}/+/service-accounts/+`) and the
backup of every [`RabbitMQVhost`](../c5c3/rabbitmqvhost-crd.md) order
(`kv-v2/{data,metadata}/openstack/rabbitmq/{ns}/+/credentials`). `delete` sits on
the data and the metadata leaves of all three path pairs. When a
`DeletionPolicy: Delete` PushSecret is torn down, ESO soft-deletes the data leaf
and then deletes the metadata leaf, which removes the key with every version.
These paths are namespace-templated — `{ns}` resolves to
the caller's own `service_account_namespace` — so a tenant's PushSecret cannot
write another tenant's KV leaf. See the
[infrastructure manifests reference](./infrastructure-manifests.md).

## Secret Paths

All secrets are stored under the `kv-v2/` mount point (KV version 2 engine).

### Bootstrap Secrets

| Path | Keys | Provisioned By | Consumed By |
| --- | --- | --- | --- |
| `kv-v2/bootstrap/<namespace>/<keystone>/admin` | `password` | `write-bootstrap-secrets.sh` (per **Managed-mode** ControlPlane; default `.../openstack/controlplane-keystone/admin`) | Operator-created ExternalSecret `{controlplane.Name}-keystone-admin-credentials` (default `controlplane-keystone-admin-credentials`); on kind additionally the overlay's `keystone-admin` ExternalSecret (default identity) |
| `kv-v2/bootstrap/<namespace>/<horizon>/secret-key` | `secret-key` | `write-bootstrap-secrets.sh` (per **Managed-mode** ControlPlane; default `.../openstack/controlplane-horizon/secret-key`) | On kind the overlay's `horizon-secret-key` ExternalSecret (default identity); per-CR ExternalSecrets in test namespaces |
| `kv-v2/infrastructure/mariadb` | `root-password` | `write-bootstrap-secrets.sh` | On kind the overlay's `mariadb-root-password` ExternalSecret; in production a non-kind Flux MariaDB baseline provides the `mariadb-root-password` Secret itself |
| `kv-v2/bootstrap/openstack/garage/admin-token` | `token` | `write-bootstrap-secrets.sh` (unconditional; Garage is base infra) | The kind overlay's `garage-admin-token` ExternalSecret in `shared-services` → `GarageCluster.spec.admin.adminTokenSecretRef` |
| `kv-v2/bootstrap/openstack/garage/s3-credentials` | `access-key-id` (`GK`-prefixed), `secret-access-key` | `write-bootstrap-secrets.sh` (unconditional) | The kind overlay's `garage-s3-credentials` ExternalSecret in `shared-services` → `GarageKey.spec.importKey.secretRef`, plus a second copy in `openstack` for the Glance consumers |
| `kv-v2/bootstrap/openstack/openbao-instance/unseal-key` | `key` | `write-bootstrap-secrets.sh` (unconditional) | The kind overlay's `openbao-instance-unseal-key` ExternalSecret (`refreshPolicy: CreatedOnce`) → the Secret the openbao-operator mounts as the proving instance's static seal. Never rotated |
| `kv-v2/openstack/keystone/openstack/standalone/db` | `username`, `password` | `write-bootstrap-secrets.sh` (standalone/brownfield only) | The kind overlay's `keystone-db` ExternalSecret, serving standalone (non-ControlPlane) Keystone demos |

**Note:** The stage-(a) per-ControlPlane static path
`openstack/keystone/{ns}/{name}/db` (c5c3 operator helper
`dbCredentialRemoteKeyFor`) is **no longer seeded** (#439): managed-mode
ControlPlanes draw short-lived, engine-issued credentials from
`database/mariadb/creds/keystone-{ns}` instead. The static path derivation is
retained only for the `credentialsMode: Static` opt-out (brownfield migration).
Seed that KV path manually; see
`docs/guides/keystone/migrate-keystone-db-to-dynamic-credentials.md`.

### OpenBao paths per ControlPlane mode

Which OpenBao paths exist for a ControlPlane depends on its Keystone identity
mode (`spec.services.keystone.mode`). Seeding is a **Managed-mode** concern only;
an **External-mode** ControlPlane wraps a pre-existing Keystone whose credentials
were never minted by this operator, so no seeding script runs for it. In both
modes the per-tenant `openbao-tenant-store` SecretStore the c5c3 operator
provisions for the ControlPlane (`reconcileESOTenantStore`) is what reaches these
paths, authenticating as the namespace-templated `eso-tenant` identity.

**Both modes** — created on demand by ESO, never seeded. ESO's first PushSecret
CREATES the KV leaf and stamps `custom_metadata.managed-by=external-secrets`
itself (the managed-by guard only rejects a *pre-existing* leaf lacking that
marker, so a first push to a never-seeded path always succeeds):

| Path (under the `kv-v2` mount) | Written by | Read back by |
| --- | --- | --- |
| `openstack/keystone/{ns}/{cp}/admin/app-credential` | c5c3 operator admin-AC backup PushSecret (`adminAppCredentialRemoteKeyFor`, `DeletionPolicy: Delete`) | per-CR `k-orc-clouds-yaml` ExternalSecret (`ensureKORCCloudsYAMLExternalSecret`) |
| `openstack/keystone/{ns}/{name}/service-accounts/credentials` | c5c3 operator per-registration backup PushSecret (`keystoneServiceRemoteKeyFor`, one per `KeystoneService` CR — `{ns}/{name}` is that CR's) | the matching per-registration ExternalSecret |
| `openstack/rabbitmq/{ns}/{name}-{hash}-vhost/credentials` | c5c3 operator backup PushSecret of a `RabbitMQVhost` order (`rabbitMQVhostRemoteKeyFor`, `DeletionPolicy: Delete`; `{ns}` is the ControlPlane's namespace, `{name}` the order's) | nothing: OpenBao is the store of record, and the delivered Secret is written from the source Secret |

**Managed mode additionally** — seeded and/or backed up because the operator owns
the Keystone lifecycle:

| Path (under the `kv-v2` mount) | Provisioned |
| --- | --- |
| `bootstrap/{ns}/{cp}-keystone/admin` | seeded by `write-bootstrap-secrets.sh` (ESO-adoption-marked), later overwritten by the keystone-operator Model B rotation PushSecret |
| `bootstrap/{ns}/{cp}-horizon/secret-key` | seeded by `write-bootstrap-secrets.sh` |
| `openstack/keystone/{ns}/{cp}-keystone/fernet-keys` | keystone-operator backup PushSecret (`reconcile_fernet.go`) |
| `openstack/keystone/{ns}/{cp}-keystone/credential-keys` | keystone-operator backup PushSecret (`reconcile_credential.go`) |
| `database/mariadb/creds/keystone-{ns}` (database engine, not KV) | dynamic, short-lived leases issued by the `database` engine role provisioned by `setup-database-tenant.sh` |

**External mode** — no seeding script runs for the ControlPlane and no bootstrap
path is created for it. The **only** OpenBao-side prerequisites are the one-time
cluster bootstrap:

- the secret engines (`setup-secret-engines.sh`),
- the `eso-tenant` Kubernetes-auth role (`setup-auth.sh`),
- the templated `eso-tenant` policy (`setup-policies.sh`),

plus the infra-stack `openbao-ca-issuer` ClusterIssuer that signs the tenant
store's mTLS client certificate. Neither `setup-eso-tenant.sh` nor
`setup-database-tenant.sh` is needed: the c5c3 operator provisions the per-tenant
store itself, and an External-mode ControlPlane has no managed database. The
app-credential and declared service-account paths above are still created on the
operator's first push, as in Managed mode.

### ESO Integration

The ClusterSecretStore `openbao-cluster-store` connects the External Secrets Operator
to OpenBao. ExternalSecret resources reference this store to pull secrets into
Kubernetes.

**Note:** The shared `openbao-cluster-store` is now namespace-restricted. Its
`spec.conditions` (`deploy/bases/eso-store/clustersecretstore.yaml`) limit which namespaces
may reference it to `openstack` and `shared-services`. The first hosts the static
infrastructure ExternalSecrets listed below; the second hosts the Garage ones that
sit next to the object store. Per-ControlPlane Keystone key material is
no longer read or written through this shared store; each ControlPlane uses its
own namespaced `openbao-tenant-store` (backed by the per-tenant `eso-tenant`
identity, provisioned by `setup-eso-tenant.sh`). Allowed namespaces depend on
the deployment.

| ExternalSecret | Namespace | Remote Path | Remote Property | K8s Secret Name | K8s Secret Key |
| --- | --- | --- | --- | --- | --- |
| `{controlplane.Name}-keystone-admin-credentials` | `openstack` | `bootstrap/{ns}/{name}-keystone/admin` (default `bootstrap/openstack/controlplane-keystone/admin`) | `password` | `{controlplane.Name}-keystone-admin-credentials` | `password` |
| `{controlplane.Name}-keystone-db-credentials` | `openstack` | Dynamic (default): generator-backed via `VaultDynamicSecret` reading `database/mariadb/creds/keystone-{ns}` (no KV remote path); Static opt-out: `openstack/keystone/{ns}/{name}/db` | `username`, `password` | `{controlplane.Name}-keystone-db-credentials` | `username`, `password` |
| `{controlplane.Name}-glance-db-credentials` | `openstack` | Dynamic (default): generator-backed via `VaultDynamicSecret` reading `database/mariadb/creds/glance-{ns}` (no KV remote path); Static opt-out: `openstack/glance/{ns}/{name}/db` | `username`, `password` | `{controlplane.Name}-glance-db-credentials` | `username`, `password` |
| `{controlplane.Name}-placement-db-credentials` | `openstack` | Dynamic (default): generator-backed via `VaultDynamicSecret` reading `database/mariadb/creds/placement-{ns}` (no KV remote path); Static opt-out: `openstack/placement/{ns}/{name}/db` | `username`, `password` | `{controlplane.Name}-placement-db-credentials` | `username`, `password` |
| `{controlplane.Name}-neutron-db-credentials` | `openstack` | Dynamic (default): generator-backed via `VaultDynamicSecret` reading `database/mariadb/creds/neutron-{ns}` (no KV remote path); Static opt-out: `openstack/neutron/{ns}/{name}/db` | `username`, `password` | `{controlplane.Name}-neutron-db-credentials` | `username`, `password` |
| `{controlplane.Name}-cinder-db-credentials` | `openstack` | Dynamic (default): generator-backed via `VaultDynamicSecret` reading `database/mariadb/creds/cinder-{ns}` (no KV remote path); Static opt-out: `openstack/cinder/{ns}/{name}/db` | `username`, `password` | `{controlplane.Name}-cinder-db-credentials` | `username`, `password` |
| `keystone-admin` (devstack) | `openstack` | `bootstrap/openstack/controlplane-keystone/admin` | `password` | `keystone-admin` | `password` |
| `mariadb-root-password` (devstack) | `openstack` | `infrastructure/mariadb` | `root-password` | `mariadb-root-password` | `password` |
| `keystone-db` (devstack) | `openstack` | `openstack/keystone/openstack/standalone/db` | `username`, `password` | `keystone-db` | `username`, `password` |
| `neutron-db` (devstack) | `openstack` | `openstack/neutron/openstack/standalone/db` | `username`, `password` | `neutron-db` | `username`, `password` |
| `cinder-db` (devstack) | `openstack` | `openstack/cinder/openstack/standalone/db` | `username`, `password` | `cinder-db` | `username`, `password` |
| `nova-api-db` (devstack) | `openstack` | `openstack/nova/openstack/standalone/api-db` | `username`, `password` | `nova-api-db` | `username`, `password` |
| `nova-db` (devstack) | `openstack` | `openstack/nova/openstack/standalone/db` | `username`, `password` | `nova-db` | `username`, `password` |

**Note:** `deploy/bases/eso-store/` supplies no static application
ExternalSecrets; it renders only `clustersecretstore.yaml`. The admin and database
ExternalSecrets are now projected **per-ControlPlane** by the c5c3 operator: the
`{controlplane.Name}-keystone-admin-credentials` ExternalSecret by the
`reconcileAdminPassword` sub-reconciler (remote key
`bootstrap/{ns}/{name}-keystone/admin`), and the
`{controlplane.Name}-keystone-db-credentials` ExternalSecret by the
`reconcileDBCredentials` sub-reconciler (Dynamic default: backed by a
`VaultDynamicSecret` generator reading `database/mariadb/creds/keystone-{ns}`;
Static opt-out: KV remote key `openstack/keystone/{ns}/{name}/db`, seeded
manually). Neither the flat database path `openstack/keystone/db` nor the
stage-(a) per-ControlPlane static path is seeded anymore.

**Note:** The `keystone-admin`, `mariadb-root-password`, and `keystone-db`
ExternalSecrets are **development shims** under
`deploy/bases/devstack/infrastructure/`, shared by the kind and metal-stack overlays
(`keystone-admin-externalsecret.yaml`, `mariadb-root-password-externalsecret.yaml`,
`keystone-db-externalsecret.yaml`). They support the standalone Quick Start and
the keystone/infrastructure e2e, Tempest, and chaos suites, which reference
plain Secret names. These shims are **not** deployed in production.
A deployment that composes the reusable stages without the devstack base must
supply the standalone Keystone credentials and the MariaDB root Secret itself.

**Note:** The ExternalSecret `remoteRef.key` is the path **under** the store's mount
path. The ClusterSecretStore already sets `path: kv-v2`, so ExternalSecrets use
`infrastructure/mariadb` (not `kv-v2/infrastructure/mariadb`).

**Note:** The `mariadb-root-password` ExternalSecret maps the OpenBao key
`root-password` to the Kubernetes Secret key `password`. The MariaDB CR
references this Secret with `rootPasswordSecretKeyRef.key: password`, which
reads the key specified. The MariaDB CRD uses a standard `SecretKeySelector`
with no key remapping.

## OpenBao HelmRelease

**File:** `deploy/bases/shared-openbao/helmrelease.yaml`

| Property | Value |
| --- | --- |
| Target namespace | `shared-services` |
| Chart | `openbao` |
| Version constraint | `>=0.5.0 <1.0.0` |
| Source | `openbao` HelmRepository |
| Dependencies | `cert-manager` in `cert-manager` namespace |

### HA Raft Configuration

| Setting | Value |
| --- | --- |
| Replicas | 3 |
| Storage backend | Raft |
| Raft data path | `/openbao/data` |
| PVC size | `10Gi` |
| PVC storage class | `local-path` |
| Leader election | Automatic via Raft consensus |

All 3 replicas are configured with `retry_join` stanzas pointing to each other's
headless service DNS names (`openbao-0.openbao-internal`, `openbao-1.openbao-internal`,
`openbao-2.openbao-internal`), enabling automatic cluster formation at startup.

### TLS Configuration

| Setting | Value |
| --- | --- |
| TLS certificate | `/openbao/tls/tls.crt` |
| TLS key | `/openbao/tls/tls.key` |
| Listener address | `[::]:8200` (dual-stack) |
| Cluster address | `[::]:8201` |
| TLS disabled | `false` |
| Certificate source | `openbao-tls` Secret (cert-manager) |
| Certificate duration | `8760h` (1 year) |
| Renewal window | `720h` (30 days before expiry) |
| `tls_client_ca_file` | `/openbao/tls/ca.crt` — CA the listener uses to verify presented client certs. The file resolves to the `openbao-ca` CA bundle because the server cert (`openbao-tls`) and every client cert are signed by the same `openbao-ca-issuer` (see below) |
| `tls_require_and_verify_client_cert` | `true` — every TLS handshake on `:8200` must present a valid client cert; the listener rejects any connection that does not, before any application-layer auth (Kubernetes JWT, AppRole, root token) runs |

The TLS certificate is issued by the `openbao-ca-issuer` (a CA-type ClusterIssuer)
via a cert-manager Certificate resource at
`deploy/bases/tls/openbao-tls-cert.yaml`. The CA keypair itself
is bootstrapped by `selfsigned-cluster-issuer` in
`deploy/bases/tls/openbao-ca-issuer.yaml` — a SelfSigned issuer
cannot sign leaves for a separate trust chain, so the openbao trust domain owns
its own CA (mirrors the `openstack-db-ca` precedent).

The figure shows the OpenBao trust domain beside the other three.

![Issuer chains as four trust domains under the ClusterIssuer selfsigned-cluster-issuer, which signs the four CA certificates. Database: openstack-db-ca signs the MariaDB and MaxScale certificates and the Keystone database client certificate. OVN: openstack-ovn-ca signs the Northbound and Southbound server certificates, one shared client certificate and the relay certificate. OpenBao: openbao-ca signs the server certificate openbao-tls and every client certificate the listener requires, for the OpenBao pods, both ESO stores and the database credential generators. Lab only: libvirt-migration-ca signs one certificate per hypervisor node for libvirt and QEMU migration. A server accepts any client certificate of its own CA, so a certificate of one domain opens nothing in another.](../../diagrams/secrets-issuer-chains.svg)

**Client certificates.** Two additional `cert-manager.io/v1` Certificates
issue *client*-auth keypairs from the same `openbao-ca-issuer`, both
declared in `deploy/bases/tls/openbao-client-tls-cert.yaml`:

| Certificate | Secret | Consumer | Mount / Reference |
| --- | --- | --- | --- |
| `openbao-client-tls` | `openbao-client-tls` (namespace `shared-services`) | OpenBao pods themselves — Raft `retry_join` peer auth + in-pod `bao` exec via `bootstrap/*.sh` | StatefulSet volume `client-tls` mounted read-only at `/openbao/client-tls`, distinct from the server-cert mount at `/openbao/tls` |
| `eso-openbao-client-tls` | `eso-openbao-client-tls` (namespace `shared-services`) | External Secrets Operator `ClusterSecretStore/openbao-cluster-store` | `spec.provider.vault.tls.certSecretRef` / `keySecretRef` (`deploy/bases/eso-store/clustersecretstore.yaml`); Kubernetes-token `auth.kubernetes` block is unchanged — mTLS is purely a transport-layer admission gate |

Both client Certificates carry `usages: ["client auth"]` and share the
`openbao-tls` duration / `renewBefore` so server and client rotation cadences
align. The `commonName` / `dnsNames` on the client certs are identifiers only —
the OpenBao listener does not verify SANs on client auth, only the issuing CA.

**Certificate SANs:**

| SAN | Type | Cert | Usages | Purpose |
| --- | --- | --- | --- | --- |
| `openbao-0.openbao-internal` | DNS | `openbao-tls` (server) | not set | StatefulSet pod 0 |
| `openbao-1.openbao-internal` | DNS | `openbao-tls` (server) | not set | StatefulSet pod 1 |
| `openbao-2.openbao-internal` | DNS | `openbao-tls` (server) | not set | StatefulSet pod 2 |
| `openbao.shared-services.svc` | DNS | `openbao-tls` (server) | not set | Kubernetes Service endpoint |
| `127.0.0.1` | IP | `openbao-tls` (server) | not set | Pod-local loopback (bootstrap scripts, `bao_exec`) |
| `::1` | IP | `openbao-tls` (server) | not set | IPv6 loopback |
| `openbao-client.shared-services.svc` | DNS | `openbao-client-tls` | `client auth` | Identifier only; presented by OpenBao pods on Raft `retry_join` and in-pod `bao` exec. SANs are not verified by the listener for client auth — chain-to-CA is. |
| `eso-openbao-client.shared-services.svc` | DNS | `eso-openbao-client-tls` | `client auth` | Identifier only; presented by ESO `ClusterSecretStore/openbao-cluster-store` on every Vault call. SANs are not verified. |

`openbao-tls` sets no `usages` field, so cert-manager's default key usages apply.

### Resource Limits

| Resource | Request | Limit |
| --- | --- | --- |
| Memory | 256Mi | 512Mi |
| CPU | 250m | — |

### Disabled Features

| Feature | Value | Reason |
| --- | --- | --- |
| `injector.enabled` | `false` | Secrets are managed via ESO, not sidecar injection |
| `ui` | `false` | No web UI required for headless secret management |

## Idempotency Guarantees

All bootstrap scripts are designed to be safely re-run without side effects. This
table summarizes the idempotency mechanism for each script:

| Script | Guard Mechanism | Behavior on Re-run |
| --- | --- | --- |
| `init-unseal.sh` | `bao status -format=json` JSON parsing | Skips initialization if already initialized; skips unseal for already-unsealed pods |
| `setup-secret-engines.sh` | `bao secrets list` path check | Skips engine enable if mount path already exists |
| `setup-auth.sh` | `bao auth list` path check | Skips auth enable if mount path already exists; role write is upsert |
| `setup-policies.sh` | `bao policy write` upsert semantics | Overwrites existing policy with same content (no-op if unchanged) |
| `write-bootstrap-secrets.sh` | `bao kv get` existence check | Skips secret write if path already contains data |
| `setup-database-tenant.sh` | OpenBao connection and role upserts | Re-running reconciles the connection and roles to their current values |
| `setup-eso-tenant.sh` | `kubectl apply` | Reapplies the ServiceAccount, Certificate, and SecretStore manifests |

**Critical invariant:** `write-bootstrap-secrets.sh` never overwrites existing secrets.
This prevents credential rotation from being accidentally triggered by a re-run. To
rotate credentials, existing secrets must be explicitly deleted first.

## Error Handling

All scripts use `set -euo pipefail` for strict error handling:

| Flag | Behavior |
| --- | --- |
| `-e` | Exit immediately on any command failure |
| `-u` | Treat unset variables as errors |
| `-o pipefail` | Propagate failures through pipes (not just the last command) |

Scripts log timestamped status messages to stdout using ISO 8601 format. Error messages
from `bao` CLI commands are propagated to stderr by `kubectl exec`.

## Troubleshooting

### OpenBao pods not starting

Verify the TLS certificate Secret exists and is populated:

```bash
kubectl get secret openbao-tls -n shared-services -o jsonpath='{.data.tls\.crt}' | wc -c
```

If the Secret is empty or missing, check cert-manager logs:

```bash
kubectl logs -n cert-manager -l app.kubernetes.io/name=cert-manager
```

### Unseal keys lost

If the `openbao-init-keys` Secret is deleted, the unseal keys cannot be recovered.
OpenBao must be completely redeployed (delete PVCs, delete pods, re-run init):

```bash
kubectl delete pvc -n shared-services -l app.kubernetes.io/name=openbao
kubectl delete pods -n shared-services -l app.kubernetes.io/name=openbao
# Wait for pods to restart, then re-run init-unseal.sh
```

### Script fails with "permission denied"

Ensure scripts have execute permissions:

```bash
chmod +x deploy/bases/shared-openbao/bootstrap/*.sh
```

### ExternalSecrets stuck in "SecretSyncedError"

Verify the store is healthy. For a ControlPlane on the default shared store,
check the ClusterSecretStore; for one switched to a per-tenant identity via
`spec.secretStoreRef: {kind: SecretStore, name: openbao-tenant-store}`, check
the namespaced SecretStore in the tenant's namespace instead:

```bash
# Default (shared) store:
kubectl get clustersecretstore openbao-cluster-store -o jsonpath='{.status.conditions}'

# Per-tenant store (in the ControlPlane's namespace):
kubectl get secretstore openbao-tenant-store -n <namespace> -o jsonpath='{.status.conditions}'
```

For a per-tenant store, a `403`/permission-denied on push usually means the
`eso-tenant` role or the `eso-tenant` policy is missing: re-run `setup-auth.sh`
and `setup-policies.sh` (bootstrap predating this feature does not create them).

Common causes:

- OpenBao is sealed (re-run `init-unseal.sh`)
- ESO service account missing (verify `external-secrets` SA exists in `external-secrets` namespace)
- TLS trust failure (verify `openbao-tls` Secret contains `ca.crt` key)
- Missing client certificate: verify the `eso-openbao-client-tls`
  Secret exists in `shared-services` and the `ClusterSecretStore`
  `spec.provider.vault.tls.certSecretRef` / `keySecretRef` point at it. With
  `tls_require_and_verify_client_cert = true` on the listener, an absent or
  mis-referenced client cert appears as a generic TLS handshake error in the
  ESO controller log (`remote error: tls: bad certificate` or similar), before
  the request can receive an HTTP 401/403.

### Keys of deleted orders stay in the KV store

The external-secrets log carries one `could not delete secret metadata <path>`
error per deleted backup PushSecret, with `Code: 403` and `permission denied`
on the `DELETE` of the `kv-v2/metadata/...` URL:

```bash
kubectl -n external-secrets logs deploy/external-secrets | grep 'could not delete secret metadata'
```

Each of those PushSecrets gets one `Errored` event,
`failed to delete secrets from provider`, and is gone at the next reconcile.
Where OpenBao telemetry is scraped, `vault_secret_kv_count{mount_point="kv-v2/"}`
rises with every deleted order or ControlPlane.

The live `eso-tenant` policy was written before it granted `delete` on the
metadata leaves (see the [`eso-tenant` note](#operational-policies)), so ESO
soft-deletes the data leaf, gets 403 on the metadata leaf and leaves the key in
OpenBao with every version and its `custom_metadata`.

1. Write the current policies: re-run `setup-policies.sh` with `BAO_TOKEN` set,
   as in [Running the Full Bootstrap](#running-the-full-bootstrap), or run
   `make deploy-infra` on a kind rig. `bao policy write` replaces the policy in
   place and OpenBao evaluates a policy by name on each request, so the tokens
   the tenant stores already hold get the grant without a restart of
   external-secrets. From then on a deletion removes its key, unless the
   metadata `DELETE` fails after the data `DELETE` went through. ESO does not
   send it again: its retry reads the soft-deleted data as a missing key and
   reports success. Run steps 2 and 3 again after an OpenBao restart, a Raft
   leader change or an external-secrets restart that overlapped deletions.

2. List the leftover keys of one namespace. Steps 2 and 3 need `jq`, a
   kubeconfig that may list the PushSecrets of the namespace, and a `BAO_TOKEN`
   that may list, read and delete under `kv-v2/metadata/openstack/`, for
   example the root token the bootstrap uses. `bao_exec` hands the token to
   `bao` over stdin, so it appears in no command line:

   ```bash
   NS=<namespace>
   bao_exec() {
     printf '%s\n' "${BAO_TOKEN}" | kubectl exec -i -n shared-services openbao-0 -- \
       env BAO_ADDR=https://127.0.0.1:8200 VAULT_CACERT=/openbao/tls/ca.crt \
       VAULT_CLIENT_CERT=/openbao/client-tls/tls.crt \
       VAULT_CLIENT_KEY=/openbao/client-tls/tls.key \
       sh -c 'read -r BAO_TOKEN; export BAO_TOKEN; exec "$@"' _ "$@"
   }
   # entries <prefix>: what kv list shows under <prefix>, nothing for an empty one.
   entries() {
     local out err
     err="$(mktemp)"
     if out="$(bao_exec bao kv list -format=json -mount=kv-v2 "$1" 2>"${err}")"; then
       jq -r '.[]' <<<"${out}"
     elif ! grep -qi 'no value found' "${err}" &&
       ! jq -e 'length == 0' <<<"${out}" >/dev/null 2>&1; then
       echo "ERROR: could not list $1: $(cat "${err}")" >&2
     fi
     rm -f "${err}"
   }
   # pushed <path>: succeeds when a PushSecret in ${NS} pushes to <path>, and
   # when the PushSecrets cannot be listed.
   pushed() {
     local out
     if ! out="$(kubectl get pushsecrets.external-secrets.io -n "${NS}" -o json)"; then
       echo "ERROR: could not list the PushSecrets in ${NS}" >&2
       return 0
     fi
     jq -e --arg path "$1" \
       'any(.items[].spec.data[]?; .match.remoteRef.remoteKey == $path)' \
       <<<"${out}" >/dev/null
   }
   # leftover <path>: prints <path> when ESO wrote it, its current version is
   # soft-deleted (its deletion_time is set and has passed) and no PushSecret
   # pushes to it.
   leftover() {
     local out err
     err="$(mktemp)"
     if out="$(bao_exec bao kv metadata get -format=json -mount=kv-v2 "$1" 2>"${err}")"; then
       out="$(jq -r --arg path "$1" '
         (.data.versions[(.data.current_version | tostring)].deletion_time // "") as $t |
         select(
           .data.custom_metadata."managed-by" == "external-secrets" and
           $t != "" and
           ($t | sub("\\.[0-9]+"; "") | fromdateiso8601) <= now
         ) | $path' <<<"${out}")"
       if [ -n "${out}" ] && ! pushed "$1"; then
         echo "${out}"
       fi
     elif ! grep -qi 'no value found' "${err}"; then
       echo "ERROR: could not read $1: $(cat "${err}")" >&2
     fi
     rm -f "${err}"
   }
   {
     entries "openstack/keystone/${NS}" | grep '/$' | while IFS= read -r owner; do
       leftover "openstack/keystone/${NS}/${owner}admin/app-credential"
       entries "openstack/keystone/${NS}/${owner}service-accounts" | grep -v '/$' |
         while IFS= read -r leaf; do
           leftover "openstack/keystone/${NS}/${owner}service-accounts/${leaf}"
         done
     done
     entries "openstack/rabbitmq/${NS}" | grep '/$' | while IFS= read -r owner; do
       leftover "openstack/rabbitmq/${NS}/${owner}credentials"
     done
   } | tee leftovers.txt
   ```

   The walk takes every owner under `openstack/keystone/<namespace>` and
   `openstack/rabbitmq/<namespace>` and checks its admin application credential,
   its service-account leaves and its RabbitMQ credentials. It prints a path
   only when the key carries `managed-by=external-secrets`, its current version
   is soft-deleted, which means its `deletion_time` is set and has passed, and
   no PushSecret in the namespace pushes to it. Every backup PushSecret lives
   in the namespace its path names, and a deleted order's PushSecret is gone.
   The current version of a live order's backup has an empty `deletion_time`.
   Where the mount or the key sets `delete_version_after`, that version expires
   too, and the order's PushSecret keeps the key out of the list. A prefix that
   holds no key prints nothing. An `ERROR:` line means a list or a read failed
   and `leftovers.txt` is incomplete, so run the step again. The walk runs one
   `kubectl exec` per prefix and per candidate path and one `kubectl get` per
   soft-deleted key, and its run time grows with the number of keys.

3. Review `leftovers.txt`, then delete each key from the same shell, which still
   defines `NS`, `bao_exec`, `pushed` and `leftover`. The delete is permanent: it
   removes every version and the custom metadata, and OpenBao cannot restore the
   key. A backup path follows from its owner's name, so an order or ControlPlane
   re-created under the same name writes a live version to a path the list
   holds. The loop therefore runs `leftover` on each path again right before it
   deletes it, and keeps the key of an order or ControlPlane re-created after
   step 2, which it reports with a `SKIP:` line.

   ```bash
   while IFS= read -r path; do
     if [ -n "$(leftover "${path}")" ]; then
       bao_exec bao kv metadata delete -mount=kv-v2 "${path}"
     else
       echo "SKIP: ${path} is no longer a leftover (live again, gone, or unreadable)" >&2
     fi
   done < leftovers.txt
   ```

   Step 2 prints nothing afterwards.

### Verify mTLS enforcement

Confirm the listener rejects a client that does not present a valid certificate.
The probe runs entirely inside the pod (so the CA bundle is on the
filesystem and reaches the loopback listener) and exits **non-zero** on success,
because the handshake must fail:

```bash
# Expected output ends with:
#   curl: (35) ... alert certificate required        OR
#   curl: (56) ... tls: certificate required         OR
#   exit code 35/56 from curl with no body returned.
# Exit code MUST be non-zero. A 200 OK from this command would indicate that
# tls_require_and_verify_client_cert is NOT being enforced and is a P0 incident.
kubectl exec -n shared-services openbao-0 -- \
  sh -c 'curl --cacert /openbao/tls/ca.crt -sS -o /dev/null \
             -w "http_code=%{http_code}\n" \
             https://127.0.0.1:8200/v1/sys/health; echo "exit=$?"'
```

Then confirm the same call succeeds **with** the client cert (this is what
`bao_exec` does on every reconcile):

```bash
# Expected: http_code=200 (or 429 if standby), exit=0.
kubectl exec -n shared-services openbao-0 -- \
  sh -c 'curl --cacert /openbao/tls/ca.crt \
             --cert   /openbao/client-tls/tls.crt \
             --key    /openbao/client-tls/tls.key \
             -sS -o /dev/null -w "http_code=%{http_code}\n" \
             https://127.0.0.1:8200/v1/sys/health; echo "exit=$?"'
```

If the first command unexpectedly returns `http_code=200`, the listener is not
enforcing client-cert auth: re-check
`deploy/bases/shared-openbao/helmrelease.yaml` for `tls_client_ca_file` and
`tls_require_and_verify_client_cert = true`, and that the HelmRelease has
reconciled (`kubectl get helmrelease openbao -n shared-services`).

## Related Resources

- [Infrastructure Manifests](./infrastructure-manifests.md) — FluxCD base deployment
- `deploy/bases/shared-openbao/helmrelease.yaml` — OpenBao HelmRelease
- `deploy/bases/tls/openbao-tls-cert.yaml` — server TLS Certificate
- `deploy/bases/tls/openbao-client-tls-cert.yaml` — client TLS Certificates
- `deploy/bases/eso-store/clustersecretstore.yaml` — ClusterSecretStore configuration (now uses client-cert mTLS); the only resource the production ESO kustomization renders
- `deploy/bases/devstack/infrastructure/` — shared development ExternalSecret shims (`keystone-admin`, `mariadb-root-password`, `keystone-db`)
