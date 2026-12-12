---
title: Keystone Preflight
quadrant: operator
---

# Keystone Preflight

`hack/keystone-preflight.py` reads a Keystone that CobaltCore OpenStack does
not run, for example one that Kolla-Ansible deployed, and changes nothing. It
stops when the OpenStack release or the schema of that Keystone differs from
the release a ControlPlane would run. It records the catalog and the admin
identity, and it maps the Keystone configuration to ControlPlane fields. A
setting that no field takes is a finding in the report, and the operator of
the cloud decides on it.

The preflight is the first step of the takeover that
[Brownfield Keystone Adoption](../../future/brownfield-keystone-adoption.md)
sketches. `spec.services.keystone.extraConfig`, `policyOverrides` and
`rotationInterval` are forbidden in External mode, so the spec fragment the
preflight writes is the part of a Managed-mode ControlPlane that the takeover
has to carry. It is never applied to an External-mode ControlPlane.

---

## Steps and where they run

| Step | Runs on | Needs | Reads |
|------|---------|-------|-------|
| `collect` | a host of the existing installation | the script file, Python 3.9, the container engine | `/etc/keystone` and the database through the Keystone container, two optional host files, the identity API |
| `report` | a checkout of this repository | Python 3.9 | one or more bundles, the option catalog under `operators/keystone/api/v1alpha1/catalogs/` |
| `tables` | a checkout of this repository | Python 3.9 | nothing; it prints the tables `report` judges with |

The script uses the standard library only. `collect` needs nothing but the
file, so it can be copied to a controller that has no checkout.

### collect

```text
hack/keystone-preflight.py collect --exec '<prefix>' --out <dir>
    [--name <label>] [--fernet-crontab <file>] [--httpd-conf <file>] [--skip-api]
```

`--exec` is the command prefix that runs a command in the running Keystone
container. The script splits it with `shlex.split`, appends the command as
arguments and runs it without a shell. The prefix has to pass stdin, as
`docker exec -i` does, because the schema program goes into the container on
stdin. `--name` labels the bundle and defaults to the host name.

The commands `collect` runs in the container, all of them reads:

1. `cat /etc/keystone/keystone.conf`. The script parses the INI text with a
   reader of its own that keeps every value of a repeated key (an oslo.config
   `MultiStrOpt` such as `[federation] trusted_dashboard`), joins continuation
   lines and skips `#` and `;` comments.
2. `keystone-manage --version`. The version is the first `\d+\.\d+\.\d+` in
   its output.
3. `sh -c 'head -n 1 "$(command -v keystone-manage)"'` for the interpreter of
   the `#!` line, then that interpreter with a program on stdin. The program
   reads `[database] connection`, opens it with `sqlalchemy.create_engine`,
   runs `SELECT version_num FROM alembic_version` and prints the rows as a
   JSON list. On an exception it prints `ERROR: <class>: <message>` without
   the URL and the password.
4. `ls -1` of the Fernet key repository (`[fernet_tokens] key_repository`,
   default `/etc/keystone/fernet-keys`) and of the credential key repository
   (`[credential] key_repository`, default `/etc/keystone/credential-keys`).
   Only the file names are read. A credential key repository that does not
   exist counts as zero keys.
5. `cat` of the policy file: `[oslo_policy] policy_file` when set (relative to
   `/etc/keystone/`), otherwise `policy.yaml`, then `policy.json`. `collect`
   skips a missing file.
6. `ls -1` of `[identity] domain_config_dir` (default `/etc/keystone/domains`)
   and `cat` of every `keystone.<domain>.conf` in it. `collect` skips a
   missing directory.

`--fernet-crontab` and `--httpd-conf` name files on the host. Kolla-Ansible
renders them as `/etc/kolla/keystone-fernet/crontab` and
`/etc/kolla/keystone-httpd/httpd-keystone.conf`. Without the crontab the
report cannot derive the rotation interval; without the Apache file it cannot
map the OpenID Connect directives.

### Commands on a Kolla-Ansible host

Run `collect` on each controller, with the variables of Kolla-Ansible's
`admin-openrc.sh` in the environment. With Docker:

```bash
. /etc/kolla/admin-openrc.sh
python3 keystone-preflight.py collect \
  --exec 'docker exec -i keystone' \
  --out "$HOME/keystone-preflight/$(hostname)" \
  --fernet-crontab /etc/kolla/keystone-fernet/crontab \
  --httpd-conf /etc/kolla/keystone-httpd/httpd-keystone.conf
```

With Podman as the container engine, the prefix is
`--exec 'podman exec -i keystone'`. A user who may run the engine only
through sudo puts it in front: `--exec 'sudo docker exec -i keystone'`. The
API record is the same on every controller, so the second and later
controllers can pass `--skip-api`.

Copy the bundles to a checkout and judge them against the release the
ControlPlane would run:

```bash
hack/keystone-preflight.py report --release 2026.1 \
  --out keystone-preflight/report \
  keystone-preflight/ctl1 keystone-preflight/ctl2 keystone-preflight/ctl3
```

A Keystone in Kubernetes is read the same way. The e2e suite runs:

```bash
OS_AUTH_URL="http://127.0.0.1:15000/v3" OS_USERNAME=admin \
  OS_PASSWORD="..." OS_PROJECT_NAME=admin \
  python3 hack/keystone-preflight.py collect \
  --exec "kubectl exec -i -n brownfield-keystone deploy/keystone -c keystone --" \
  --out preflight/bundle --name fixture
```

## The bundle

```text
<out>/facts.json
<out>/keystone.conf                      redacted
<out>/policy.yaml or policy.json         optional, verbatim
<out>/domains/keystone.<domain>.conf     redacted
<out>/fernet-crontab                     optional, verbatim
<out>/httpd-keystone.conf                optional, redacted
<out>/api.json                           unless --skip-api
```

`facts.json` holds `version` (1), `name`, `keystone_version`,
`alembic_versions` (a list), `fernet` and `credential` (each with
`repository` and `key_files`), `policy_file` (a name or null) and `redacted`
(a list of `file`, `section` and `key`).

Redaction happens before anything is written:

- The whole value becomes `<redacted>` for an option named `password`,
  `admin_token`, `hmac_keys` or `memcache_secret_key`, or ending in
  `_password`, `_secret`, `_passphrase` or `_key`.
- `[cache] backend_argument` holds `<argname>:<value>`. When the argname is
  such a name, as in `password:<value>`, the value is replaced and the
  argname stays.
- In every other value, each `user:password@` of a URL keeps the user and
  loses the password, as in `[database] connection` and `transport_url`,
  also for a host of `transport_url` on a continuation line. The password
  runs to the first `@`, as SQLAlchemy reads it, and on to the last `@`
  before the next host, path or query, as oslo.messaging reads it.
- In the Apache file, the arguments of every directive whose name ends in
  `Secret`, `Passphrase`, `Password`, `SharedKeys` or `BearerToken` are
  replaced, among them `OIDCClientSecret`, `OIDCCryptoPassphrase`,
  `OIDCOAuthVerifySharedKeys` and `OIDCOAuthIntrospectionClientAuthBearerToken`.
  So are the arguments of `OIDCOutgoingProxy` and `OIDCProviderSignedJwksUri`,
  which can hold a `username:password` or a symmetric key. The name is read
  as Apache reads it: from the line that a trailing `\` joins with the next,
  so a continuation can split it, and without its quotes. A secret directive
  becomes one line.

Every redaction is listed in `facts.json`. No key file is read, and the token
of the API record is not stored. `collect` writes into a temporary directory
beside `<out>` and renames it after the last read, so a failed run leaves no
bundle. `<out>` must not exist or must be empty.

### The API record

Unless `--skip-api` is set, `collect` reads the identity API with a 30 s
timeout. It takes `OS_AUTH_URL`, `OS_USERNAME`, `OS_PASSWORD`,
`OS_PROJECT_NAME`, `OS_USER_DOMAIN_NAME` and `OS_PROJECT_DOMAIN_NAME` (both
default `Default`) and the optional `OS_CACERT` from the environment. Every
request goes to the base of `OS_AUTH_URL`, with `/v3` appended when the path
lacks it. The catalog is recorded as data and never used as a route, because
its URLs may not be reachable from where `collect` runs.

The requests are `POST /v3/auth/tokens` (password, project scope), then
`GET` of `/v3/services`, `/v3/endpoints`, `/v3/regions`, `/v3/domains`,
`/v3/role_assignments?user.id=<id>&include_names=true`,
`/v3/system/users/<id>/roles`, `/v3/OS-FEDERATION/identity_providers`,
`/v3/OS-FEDERATION/mappings`, and
`/v3/OS-FEDERATION/identity_providers/<id>/protocols` per identity provider.

`api.json` holds `auth_url`, `admin` (`user`, `project`, `roles`,
`system_roles`, `role_assignments`), `services`, `endpoints`, `regions`,
`domains`, `identity_providers`, `protocols` (per identity provider),
`mappings` and `errors`. A list that answers HTTP 403, or whose body carries
`"truncated": true`, is stored as far as it came, with an entry in `errors`.

## Findings

Every finding is one line `<CLASS> <id>: <message>`. A mapped finding ends in
`-> <target> = <value>`.

| Class | Meaning |
|-------|---------|
| `stop` | The takeover is not allowed. |
| `mapped` | A field takes the setting. `target` and `value` are set. |
| `unmapped` | No field takes the setting. The operator of the cloud decides. |
| `equal` | Compared, and the same on both sides. |
| `not-carried` | Plumbing that CobaltCore OpenStack provides itself, listed with the reason. |

### Release and schema

`--release` is the `spec.openStackRelease` the ControlPlane would run. The
table `RELEASES` in the script names the Keystone major and the migration
heads of each release:

| Release | Keystone major | Expand head | Contract head |
|---------|----------------|-------------|---------------|
| 2026.1 | 29 | `742c857f1dfb` | `c88cdce8f248` |
| 2026.2 | 30 | `742c857f1dfb` | `c88cdce8f248` |

Both releases have the same heads, so the major of `keystone_version` tells
them apart. The existing release is the row of that major.

- Stop `release.differs`: the existing release is not `--release`.
- Stop `schema.differs`: the rows of `alembic_version` differ from the two
  heads of `--release`, which includes an empty table.

`report` takes one bundle per Keystone host. Bundles whose Keystone majors or
`alembic_versions` differ are the stops `hosts.release` and `hosts.schema`. A
version difference below the major is the `unmapped` finding
`hosts.keystone-version`. Bundles that disagree on a `keystone.conf` value,
the policy file or a domain file produce an `unmapped` finding
`hosts.<file>.<section>.<key>` (or `hosts.<file>`) that names the bundles and
their values; the first bundle's value is evaluated. The API record comes
from the first bundle that has an `api.json`.

### Configuration options

Every `(section, key)` of the existing `keystone.conf` gets exactly one
finding with the id `<section>.<key>`. The rules, first match wins:

1. The table `NOT_CARRIED`: `not-carried`, with the reason of the group.

   | Group | Keys |
   |-------|------|
   | logging | `[DEFAULT]` `debug`, `log_file`, `log_dir`, `use_stderr`, `use_journal`, `use_syslog`, `default_log_levels`, `log_config_append`, `keystone_user`, `keystone_group` |
   | database | every key of `[database]`; the message of `connection` names host, port and database |
   | cache | `[cache] backend`, `[cache] memcache_servers`, `[memcache] servers`; the message names the servers |
   | paths and switches | `[fernet_tokens] key_repository`, `[credential] key_repository`, `[credential] max_active_keys`, `[paste_deploy] config_file`, `[oslo_policy] policy_file`, `[identity] domain_config_dir`, `[identity] domain_specific_drivers_enabled`, `[federation] sso_callback_template` |
   | messaging | `[DEFAULT] transport_url`, every key of `[oslo_messaging_rabbit]` |
   | notifications | every key of `[oslo_messaging_notifications]` while `driver` is `noop` or absent |

2. `[oslo_messaging_notifications]` with another `driver`: `unmapped`, naming
   the driver and the topics. A Keystone on CobaltCore OpenStack has no
   message bus.
3. `[federation] trusted_dashboard`: `unmapped`, listing the origins. The
   ControlPlane derives the value from `spec.services.horizon`, and several
   origins do not fit one `extraConfig` value.
4. `[auth] methods`: `mapped` to `spec.services.keystone.extraConfig.auth.methods`
   with the value as written and the owned-key note of rule 5.
   `[openid] remote_id_attribute` and `[federation] remote_id_attribute` are
   rows of the federation table under [Identity backends](#identity-backends).
5. The table `COMPARE`, evaluated for every row, also when the existing file
   lacks the key. The existing value is the explicit one or Keystone's
   default, and the comparison of booleans ignores case.

   | Key | CobaltCore OpenStack renders | Default when absent | Owned |
   |-----|------------------------------|---------------------|-------|
   | `[token] provider` | `fernet` | `fernet` | yes |
   | `[oslo_middleware] enable_proxy_headers_parsing` | `true` | `false` | yes |
   | `[oslo_policy] enforce_new_defaults` | `true` | `true` | yes |
   | `[oslo_policy] enforce_scope` | `true` on 2026.1, no such option from 2026.2 | `true` | yes |
   | `[identity] default_domain_id` | `default` | `default` | yes |
   | `[cache] enabled` | `true` | `false` | no |
   | `[fernet_tokens] max_active_keys` | `3` | `3` | yes |

   The same value is `equal`. A different value is `mapped` to
   `spec.services.keystone.extraConfig.<section>.<key>` with the existing
   value, and an owned key gets the note that admission answers the override
   with a warning. A different `max_active_keys` is `unmapped`: the
   ControlPlane projects only the rotation schedule onto the Keystone child,
   which renders its default of 3. A row whose option the catalog of
   `--release` lacks is `equal` while the file does not set it, and
   `unmapped` when it does.
6. A value that `collect` redacted: `unmapped`, because `extraConfig` is
   rendered into a ConfigMap.
7. Section and option are in the catalog of `--release`: `mapped` to
   `spec.services.keystone.extraConfig.<section>.<key>` with the value as
   written. This rule carries `[token] expiration`, `allow_expired_window`
   and `revoke_by_id`. A key set more than once, or a value that spans
   several lines, is `unmapped`: `extraConfig` takes one value per key, and
   admission rejects a newline in a value.
8. The option is a key of the section's `deprecated` map in the catalog:
   `unmapped`, with the new name.
9. Anything else: `unmapped`, "not an option of Keystone `<release>`".

### Policy file

A policy file with at least one line that is neither blank nor a `#`
comment, and that is not `{}`, is the finding `policy.file`, `mapped` to
`spec.services.keystone.policyOverrides.configMapRef.name` with the value
`keystone-preflight-policy`. `report --out` writes `policy-configmap.yaml`, a
ConfigMap of that name without a namespace whose key `policy.yaml` holds the
file verbatim. A `policy.json` goes in unchanged, because JSON is YAML. No
file, or a file without a rule, makes `policy.file` `equal`.

### Fernet and credential keys

The record `fernet` holds the number of key files, `max_active_keys`
(explicit or 3), `expiration` E (explicit or 3600), `allow_expired_window` W
(explicit or 172800) and the rotation interval I. I is 604800 s divided by
the runs per week of all crontab lines, of all bundles, whose command
contains `fernet-rotate`. The report reads the three shapes Kolla-Ansible's
generator writes: a numeric day of the week (one run a week), `*` as the day
with a numeric hour (7 runs), and `*` as the hour with a numeric minute (168
runs).

- No crontab in any bundle, or a line of another shape: I is unknown and
  `fernet.rotation` is `unmapped`, quoting the line when there is one.
- Otherwise the candidates are 86400 s (`24h`) and 604800 s (`168h`), those
  not shorter than I, because rotating less often never invalidates a token.
  The first candidate C with `ceil((E + W) / C) + 2 <= 3` makes
  `fernet.rotation` `mapped` to `spec.services.keystone.rotationInterval`,
  with a note when C is not I. Kolla-Ansible's default of two runs a week
  maps to `168h` with that note.
- No candidate fits: `fernet.rotation` is `mapped` to `168h`, and
  `fernet.max-active-keys-needed` is `unmapped` with the number of keys the
  token lifetime needs.

The record `credential_keys` holds the number of key files and `null_key`,
true when there are none. The text report then says that the existing
Keystone encrypts credentials with the null key.

### Identity backends

The rows of this section are findings with the ids `identity.<domain>.<key>`
and `federation.<provider>.<key>`. Their `target` starts with
`KeystoneIdentityBackend:`, and nothing of them enters the fragment: the
[KeystoneIdentityBackend](./identity-backend-crd.md) is written by hand.

For each `domains/keystone.<domain>.conf` with `[identity] driver = ldap` the
report names one backend of `type: LDAP` with `domain.name: <domain>` and
`domain.mode: Adopt`. Its `[ldap]` keys map through the table `LDAP_FIELDS`:

| Option | Field |
|--------|-------|
| `url`, `suffix` | `spec.ldap.url`, `spec.ldap.suffix` |
| `user`, `password` | `spec.ldap.bindCredentialsSecretRef` (Secret keys `username`, `password`) |
| `user_tree_dn`, `user_filter`, `user_objectclass`, `user_id_attribute`, `user_name_attribute`, `user_mail_attribute` | `spec.ldap.users.treeDN`, `.filter`, `.objectClass`, `.idAttribute`, `.nameAttribute`, `.mailAttribute` |
| `group_tree_dn`, `group_filter`, `group_objectclass`, `group_id_attribute`, `group_name_attribute`, `group_member_attribute` | `spec.ldap.groups.treeDN`, `.filter`, `.objectClass`, `.idAttribute`, `.nameAttribute`, `.memberAttribute` |
| `tls_cacertfile` | `spec.ldap.tls.caBundleSecretRef` |
| `use_pool`, `pool_size` | `spec.ldap.pool.enabled`, `spec.ldap.pool.size` |

Any other `[ldap]` key is `mapped` to `spec.extraOptions.<key>`. A key of
another section, or a driver other than `ldap`, is `unmapped`.

For each identity provider in `api.json` with a protocol `openid` the report
names one backend of `type: OIDC`:

| Source | Field |
|--------|-------|
| identity provider `id` | `spec.oidc.identityProviderName` |
| first entry of `remote_ids` | `spec.oidc.issuer` |
| name of the domain `domain_id` | `spec.domain.name` |
| protocol `id` | `spec.oidc.protocolID` |
| the rules of the protocol's mapping | `spec.mappings`, with the number of rules; the rules are not converted |
| `[openid] remote_id_attribute` | `spec.oidc.remoteIDAttribute` |
| `OIDCResponseType`, `OIDCScope` | `spec.oidc.responseType`, `spec.oidc.scopes` |

`[openid] remote_id_attribute` and `[federation] remote_id_attribute` are one
finding each, `openid.remote_id_attribute` and
`federation.remote_id_attribute`, because every key of `keystone.conf` has
exactly one finding. The value of `openid.remote_id_attribute` is the
`spec.oidc.remoteIDAttribute` of every OIDC backend.

`OIDCClaimPrefix`, `OIDCMetadataDir`, `OIDCRedirectURI`, `OIDCDiscoverURL`,
`OIDCXForwardedHeaders`, `OIDCCryptoPassphrase` and
`[federation] remote_id_attribute` are `not-carried`: the operator renders
them once a backend attaches. Every other `OIDC*` directive of
`httpd-keystone.conf` is `unmapped`, among them `OIDCClaimDelimiter`,
`OIDCCacheType`, `OIDCMemCacheServers`, `OIDCOAuthVerifyJwksUri` and
`OIDCOAuthVerifyCertFiles` of Kolla-Ansible's template. One more `unmapped`
row per provider says that `spec.oidc.clientID` and
`spec.oidc.clientSecretRef` were not collected and are in the `.client` file
of the provider's metadata folder. An identity provider with another protocol
is one `unmapped` finding. Identity providers without a collected
`httpd-keystone.conf` get the API rows and one `unmapped` finding
`federation.httpd-conf`.

## Output

Standard output holds the sections `Release`, `Schema`, `Catalog` (each
identity service with its endpoints by region and interface, then the
regions), `Admin identity` (user, domain, project, project roles, system
roles), `Fernet keys`, `Credential keys`, `Configuration`, `Policy` and
`Identity backends`. An entry in the `errors` of `api.json` is an `unmapped`
finding `api.<list>` under `Catalog`. The last line is
`RESULT: ok (<n> mapped, <n> unmapped)` or `RESULT: stop (<n> stops)`.

With `--out`, `report` writes into a directory that is absent or empty:

| File | Written | Content |
|------|---------|---------|
| `report.json` | always | `version` 1, `release`, `schema`, `catalog`, `admin`, `fernet`, `credential_keys`, `findings` (each with `id`, `class`, `source`, `target`, `value`, `message`), `result` |
| `controlplane-fragment.yaml` | without a stop | `spec.openStackRelease` and every `mapped` finding whose target starts with `spec.services.keystone.` |
| `policy-configmap.yaml` | without a stop, for a mapped policy file | the ConfigMap `keystone-preflight-policy` |

The fragment is block YAML with sorted keys, every scalar a double-quoted
string:

```yaml
spec:
  openStackRelease: "2026.1"
  services:
    keystone:
      extraConfig:
        token:
          allow_expired_window: "172800"
          expiration: "86400"
          revoke_by_id: "false"
      rotationInterval: "168h"
```

A JSON merge patch puts it into a Managed-mode ControlPlane:

```bash
kubectl patch --local --type merge \
  --patch-file keystone-preflight/report/controlplane-fragment.yaml \
  -f controlplane.yaml -o yaml > controlplane-merged.yaml
```

### tables

`tables` prints `RELEASES`, `COMPARE`, `NOT_CARRIED`, `LDAP_FIELDS` and the
keys of rules 3 and 4 as one JSON object with the keys `releases`, `compare`,
`not_carried`, `ldap_fields` and `special`. The tests compare it with the
operators; see [Tests](#tests).

## Exit codes

| Code | `collect` | `report` | `tables` |
|------|-----------|----------|----------|
| 0 | the bundle is written | no stop | printed |
| 1 | a read of the existing installation failed | at least one stop | not used |
| 2 | an input error: a missing variable, a non-empty `--out`, a prefix that does not run | an input error: no bundle, no `facts.json`, an unknown release, no option catalog | not used |

Errors go to stderr as one line `ERROR: <message>`. No password, token or key
content is printed or written.

## Limits

- One bundle per Keystone host. Hosts that disagree are findings, and the
  first bundle's values are evaluated.
- The fragment is for a Managed-mode ControlPlane. External mode forbids the
  fields it sets.
- Identity backends are written by hand from the tables. The preflight
  converts no mapping rules and writes no `KeystoneIdentityBackend`.
- The report records the catalog, the admin identity and the database and
  cache coordinates for the takeover fields of a later step.
- The identity backend webhook rejects the `user_allow_*` and `group_allow_*`
  options in `spec.extraOptions` while the backend is read-only, so such a
  mapped row needs a decision.
- `collect` tells a missing optional file from a failed read by the text
  `No such file or directory` on stderr. A container whose locale translates
  that text turns a missing policy file or domain directory into a failed
  read.
- The schema program runs with the interpreter of `keystone-manage`, which
  imports `sqlalchemy` and the database driver of `[database] connection` in
  every Keystone installation.

## Tests

- `tests/unit/hack/keystone_preflight.bats` runs `collect` against a stub
  container engine and a stub identity API, runs `report` on hand-written
  bundles for every rule above, and compares the output of `tables` with
  `OwnedConfigKeys`, `operatorDefaults`, the `keystone:` pins under
  `releases/` and the options `renderDomainConf` assigns from typed fields.
- `tests/container-images/verify_keystone.sh` (`test_schema_heads_match_preflight`)
  compares the `EXPAND_HEAD` and `CONTRACT_HEAD` of each Keystone image with
  the `RELEASES` row of the image's Keystone major. The `svc_keystone` filter
  of the [Build Images workflow](../ci-cd/build-images-workflow.md) names the
  script, so a change of the table runs the check.
- Block 2c of the `external-keystone` suite runs `collect` against the
  Kolla-shaped fixture, `report` for 2026.1 and 2026.2, and a server-side dry
  run of `tests/e2e/c5c3/external-keystone/09-controlplane-preflight-base.yaml`
  merged with the fragment. See
  [ControlPlane E2E Tests](../testing/controlplane-e2e-tests.md#external-keystone).
