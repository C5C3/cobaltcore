---
title: Service Accounts on Application Credentials
quadrant: operator
---

# Service Accounts on Application Credentials

> **Status: idea sketch — not implemented.** Service accounts authenticate with
> passwords today. The admin credential already runs on a Keystone application
> credential; this page sketches extending that pattern to every service
> account. It is based on an upstream analysis of keystone, placement,
> keystonemiddleware, keystoneauth, and glance_store. Verify version-specific
> behavior against the releases in use before implementation.

## Motivation

The Glance, Placement, Barbican, Cinder, Nova, and Neutron service accounts
authenticate their `[keystone_authtoken]` sections with passwords. Rotating
one of those passwords is a Secret flip with a built-in outage window: between
K-ORC applying the new
password in Keystone and the last pod rolling onto the new Secret,
keystonemiddleware fails token validation with 401. The
`CredentialRotation` flow keeps the window short, but cannot remove it.

Application credentials remove it. A user can hold several at once. Create a
new credential, roll it out, and delete the old one after the rollout; the
running config stays valid throughout. Credentials also remain valid after
password changes, carry an optional `expires_at`, and can be narrowed with
access rules. Keystone's own user guide makes the same argument: changing a
service user's password "results in immediate downtime for any application
using that password."

## Baseline: what exists today

- The ControlPlane projects a `KeystoneService` registration per declared
  built-in service, carrying the role `service` (the role Keystone's
  `identity:validate_token` policy accepts for token validation).
- K-ORC provisions the user, project, and role assignment. The operator
  generates a 256-bit password, round-trips it through OpenBao, and an
  ExternalSecret creates `password` and a password-based `clouds.yaml`
  in the service namespace.
- The shared `keystoneauth.Section()` helper renders
  `[keystone_authtoken]` with `auth_type = password` for all service
  operators; the password itself reaches the pod as the
  `OS_KEYSTONE_AUTHTOKEN__PASSWORD` environment override.
- Rotation is the `serviceAccountPassword` target of the
  [CredentialRotation CR](../reference/c5c3/controlplane-crd.md): a generation
  bump produces a new password Secret, K-ORC re-applies it, pods roll on the
  Secret digest.
- The **admin credential** already runs on an application credential. K-ORC
  creates it from a password-based bootstrap `clouds.yaml`
  (`{cp}-admin-password-cloud`) and recreates it on rotation. This sketch
  repeats that shape per service account.
- A [`KeystoneUser`](../reference/c5c3/keystoneuser-crd.md) order delivers a
  password `clouds.yaml` without a project into an assigned namespace. A
  [`KeystoneApplicationCredential`](../reference/c5c3/keystoneapplicationcredential-crd.md)
  order creates an application credential for that user, authenticated as the
  user itself, delivers it beside the order, and rotates it on a schedule with
  an overlap and a Keystone expiry. The project and the role such a credential
  scopes to come from a
  [`KeystoneProject`](../reference/c5c3/keystoneproject-crd.md) and a
  [`KeystoneRoleAssignment`](../reference/c5c3/keystoneroleassignment-crd.md)
  ordered from the same namespace.

## The upstream constraint

Keystone only allows a user to create application credentials **for
themselves**. After policy evaluation, the API rejects a request whose target
user differs from the authenticated user. It takes the project from the
scoped token; requested roles, if any, must be a subset of the token's roles.
See the [Keystone API implementation](https://opendev.org/openstack/keystone/src/branch/master/keystone/api/users.py)
and the [application-credentials guide](https://docs.openstack.org/keystone/2026.1/user/application_credentials.html).
Administrative read and delete policy is separate; it does not bypass the
create-endpoint user check. Keystone's guide also explains that detaching
credentials from their user could let a disabled user retain access, and
recommends rotating credentials to another user before disabling the creator.

The operator must authenticate **as the service user** to create the
credential. The password therefore remains a bootstrap and rotation
credential used only by the provisioning layer; the running service never
receives it.

The consumer side needs no upstream change. keystonemiddleware loads its auth
plugin through keystoneauth's generic loading, so the target configuration is
available today:

```ini
[keystone_authtoken]
auth_type = v3applicationcredential
application_credential_id = <id>
application_credential_secret = <secret>   # via environment override
service_type = placement
# No project/domain/system scope options: Keystone rejects an explicit
# scope with application credentials; tokens are always scoped to the
# credential's project.
```

A project-scoped token whose roles include `service` passes
`identity:validate_token`, and keystoneauth re-authenticates on expiry
without operator involvement.

Further constraints that shape the design:

- A token from a *restricted* application credential cannot create or delete
  application credentials. Self-rotation would require `unrestricted=true`,
  which upstream discourages. Rotation therefore always runs over the
  operator's password session.
- Deleting **or disabling** the service user destroys its application
  credentials permanently; re-enabling does not restore them.
- The embedded roles are intersected with the user's current assignments at
  every token issuance. If the user loses the `service` role, the credential
  stops producing useful tokens.

## Sketched design

Per service account, the admin pattern repeats:

1. **User and password as today.** K-ORC provisioning is unchanged.
2. **A per-account password `clouds.yaml` Secret**, the service-account
   sibling of `{cp}-admin-password-cloud`.
3. **A managed K-ORC `ApplicationCredential`** whose `cloudCredentialsRef`
   points at that Secret, so the K-ORC actuator authenticates as the service
   user when it creates the credential.
   Restricted, with optional `expiresAt` and access rules.
4. **Delivery of id and secret** through the existing OpenBao round-trip. The
   consumer Secret carries an application-credential `clouds.yaml`; the
   builder for that document already exists for the admin flow.
5. **Config switch.** `keystoneauth.Section()` gains an
   application-credential branch, and the secret reaches the pod as
   `OS_KEYSTONE_AUTHTOKEN__APPLICATION_CREDENTIAL_SECRET`; Secret digests
   continue to trigger pod rollouts.
6. **Overlapping rotation.** A new `CredentialRotation` target creates a second
   credential, flips the Secret, and deletes the old credential after the
   rollout. Password rotation becomes a separate concern with no service
   impact.

| Aspect | Password (today) | Application credential (sketch) |
|---|---|---|
| Rotation | Secret flip with a 401 window | Overlapping, no outage window |
| Password change | Breaks the service immediately | No service impact |
| Expiry | None | `expires_at`, token lifetime capped to it |
| Least privilege | Full user rights | Access rules possible |
| Provisioning | Admin sets the password | Bootstrap password still required |

The change surface in the repository is contained: the `Section()` helper in
`internal/common/keystoneauth`, the one service-account provisioning path (the
`KeystoneService` controller, which serves both the registrations the
ControlPlane projects for its built-in services and standalone CRs written by
hand), the six `ServiceUserSpec` CRD surfaces and their config-ownership
catalogs, and the rotation target.

## Risks and open questions

- **K-ORC as a non-admin.** The `KeystoneApplicationCredential` order runs the
  `ApplicationCredential` actuator authenticated as the service user itself,
  with a password `clouds.yaml` scoped to the user's project, and the
  `keystone-user` e2e suite exercises that path against a live Keystone:
  creation, the list K-ORC adopts through, and deletion after a rotation. The
  built-in service accounts would take the same path; what remains open for
  them is the move of their registrations, not the actuator.
- **User disable is destructive.** An accidental disable of a service user
  deletes its credentials with no recovery path. The operator should have no
  disable path for service accounts, and credential recreation must heal the
  case.
- **Glance backend gap, closed by the release floor.** `glance_store` added
  application-credential support for its Swift and Cinder backends in 2026.1;
  that is the current supported release floor
  ([release notes](https://docs.openstack.org/releasenotes/glance_store/2026.1.html)).
- **Keystone hardening.** Keystone's development branch continues to tighten
  delegated-token handling and access-rule ownership checks in its
  [API](https://opendev.org/openstack/keystone/src/branch/master/keystone/api/users.py)
  and
  [application-credential manager](https://opendev.org/openstack/keystone/src/branch/master/keystone/application_credential/core.py).
  Confirm that the Keystone release in use includes the relevant changes
  before implementation.
- **`service_type` should be set** in `[keystone_authtoken]` in any case:
  without it, keystonemiddleware rejects incoming user tokens that were issued
  from application credentials with access rules. See Keystone's
  [access-rules configuration](https://docs.openstack.org/keystone/2026.1/user/application_credentials.html#access-rules).

## Suggested next steps

Triage the spike first: create an application credential through K-ORC
authenticated as a service user, against a kind cluster. If that holds, the
rest splits along the change surface above: the shared config helper, the
provisioning call sites, the rotation target, and the per-service CRD fields.
