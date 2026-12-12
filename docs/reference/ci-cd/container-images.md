---
title: Container Images
quadrant: infrastructure
---

# Container Images

Reference documentation for the container image build system. This covers
the contents of every service image, release configuration file formats,
constraint override tooling, and local build instructions. The eight Python
service images (keystone, horizon, glance, placement, barbican, neutron,
cinder, nova), `nova-compute`, the Tempest image and the release-independent
`ovn`, `keystone-federation-proxy`, `backup-shifter`, `libvirt`,
`openstack-hypervisor-operator` and `kvm-node-agent` are built by the root
flake from `images/<name>/image.nix`, and the operator images from
`nix/lib/operator-image.nix`, as
[Nix Image Build](./nix-image-build.md) describes; the sections below name
what each of them carries.

## Image Hierarchy

No Dockerfile is left. Every image is an output of the root flake: an image
under `images/` is built from `images/<name>/image.nix`, an operator image
from `nix/lib/operator-image.nix`
([Nix Image Build](./nix-image-build.md#operator-images)).

The figure shows which file of the repository feeds which step of a service
image build. Before the build, `hack/nix-lock.sh` turns the release pins, the
constraint overrides, the patches and the base pins into the lock under
`nix/locks/<release>/<name>/`, and the lock is committed
([Python environments and locks](./nix-image-build.md#python-environments-and-locks)).
`nix build` reads that lock: it fetches the source by commit and hash, builds
the venv and assembles the image. nova-compute is a second build from the
nova lock.

![The build of a service image on the Nix path, in three frames. Repository: releases/{release}/source-refs.yaml, upper-constraints.txt and extra-packages.yaml, overrides/{release}/constraints.txt, nix/base-requirements.txt, flake.nix with flake.lock, patches/{service}/{release}/*.patch, nix/lib/python-env.nix, images/{service}/image.nix, nix/lib/service-image.nix and nix/lib/fhs-layout.nix. Before the build, hack/nix-lock.sh, run as make nix-lock on a developer machine or a Renovate branch, resolves the source ref to a commit and its NAR hash, merges the constraint overrides on a copy, adds the base pins and runs uv lock. It writes sources.json, pyproject.toml and uv.lock under nix/locks/{release}/{service}/. The lock is committed, and nix-lock-check fails a pull request whose locks lag the pins. The build, nix build .#{service}-{release_}-image in the job build-service-images, fetches the source by commit and hash and applies the patches sources.json lists, builds the venv of uv.lock with uv2nix, and assembles the image through nix/lib/service-image.nix: the venv under /var/lib/openstack, the FHS façade, the packages image.nix names and user 42424. The result is {service}:{release}, which a pull request loads into Docker and a push sends to the registry by digest. A second build for nova reads the nova lock's nova-compute dependency group and the block nova-compute of extra-packages.yaml: images/nova-compute/image.nix builds nova-compute:{release} against the libvirt of nix/pkgs/libvirt.nix.](../../diagrams/ci-service-image-build.svg)

`ovn` compiles Open vSwitch and OVN from pinned upstream commits;
`keystone-federation-proxy` compiles mod_auth_openidc from one;
`openstack-hypervisor-operator` and `kvm-node-agent` compile a Go program from
a pinned upstream commit with the patches under `images/<name>/patches/` and
run it on the distroless-equivalent image of `nix/lib/static-image.nix`;
`libvirt` runs the libvirt of `nix/pkgs/libvirt.nix` with the QEMU of
`images/libvirt/qemu.nix`. Each is described under
[Release-independent images](#release-independent-images).

## Service Images

CI builds, verifies and publishes these images through the
[Build Images Workflow](build-images-workflow.md). The figure shows the three
jobs every run executes, the pull request path, which ends after the loaded
image is scanned and verified, and the push path, which pushes by digest and
then merges, attests and signs. The service images build from Nix through the
`build-nix-image` action, and their unit tests run as Nix builds.
[PR vs Push Behavior](build-images-workflow.md#pr-vs-push-behavior) lists the
differences aspect by aspect.

![The image build workflow on its two paths. On every run, nix-flake-check runs nix flake check, the Nix lint and the checks of the flake, and nix-lock-check runs hack/nix-lock.sh --check to compare the locks and the image pins with their inputs. On every run but a manual run on a ref other than main or stable/**, generate-matrix works out the services, releases and platforms. build-service-images waits for all three, test-service-images for nix-lock-check and generate-matrix. On a pull request, build-service-images builds each service image with nix build for linux/amd64 only, scans its store paths with vulnix and uploads the report as an artifact, loads the image into the local Docker daemon, scans it with Grype without a report upload, runs tests/container-images/verify_{service}.sh and checks the option catalog of the services that have one. test-service-images runs the upstream unit tests as the Nix build .#{service}-{release_}-test-run and its check. The run ends there, and no service image is pushed. On a push or a manual run on main or stable/**, build-service-images builds for amd64 and arm64, each on its own runner, scans the store paths with vulnix, pushes by digest with skopeo and exports the digest as one artifact per platform. merge-service-images creates and pushes the manifest with the tags of the Tag Schema, generates a CycloneDX SBOM, scans the SBOM with Grype and uploads the report to the Security tab, attests the SBOM and the build provenance, and signs the image with cosign. verify-service-images pulls the image from ghcr.io and runs the verify script and the option catalog check once merge-service-images and test-service-images have passed. ghcr.io holds {service} alone, pushed on a push. No base image exists: a build reads nothing from ghcr.io, and the Cachix cache cobaltcore serves store paths when it is reachable. A manual run, workflow_dispatch, on main or stable/** takes the push path; on any other ref generate-matrix and every image job are skipped. The workflow has no tag trigger.](../../diagrams/ci-image-publish.svg)

**Library patch:** every service image, nova-compute and tempest included,
carries `nix/lib/patches/dogpile-cache-1.5.0-pymemcache-timeouts.patch`, which
`nix/lib/python-env.nix` applies to the dogpile.cache 1.5.0 of every lock
([Nix Image Build](./nix-image-build.md#python-environments-and-locks)).
dogpile.cache's `PyMemcacheBackend` drops the `socket_timeout` that oslo.cache
passes it, so without the patch a cache call against a Memcached that stops
answering blocks for as long as TCP does: one Keystone read took 213 s under a
120 s partition (#1560). With the patch, `[cache] socket_timeout` (default
1.0 s; the keystone and nova operators render 0.25 s) bounds every cache call
of Keystone and of nova-api, nova-metadata and nova-conductor, and every
pymemcache error is a cache miss. A failed `set` or
`delete` is dropped the same way: an invalidation a worker issues while it
cannot reach Memcached does not reach the other workers, and they serve the old
entry until it expires. A `socket_timeout` of `0` turns the cache off, because
every call then misses at once. `[cache] enable_retry_client` retries no network
error: the client returns a miss before the retrying wrapper sees an exception.
With
`distributed_lock` in `[cache] backend_argument`, pymemcache errors raise as
they do upstream, bounded by the timeouts: dogpile's `MemcachedLock` loops until
`add()` succeeds, and a miss there would hold every cache fill until Memcached
answers again.
`test_pymemcache_backend_bounded` in `verify_keystone.sh` and `verify_nova.sh`
checks both timeouts, `ignore_exc` and the misses in the built image. Horizon
uses pymemcache through Django instead of dogpile.cache, and the
horizon-operator renders the same bound as cache `OPTIONS`;
`test_django_pymemcache_bounded` in `verify_horizon.sh` checks those option
names against the image's Django. Upstream status: not reported; #1562 tracks
the patch.

**Library patch:** the barbican, cinder, glance and nova images, nova-compute
included, carry the castellan row of `nix/lib/python-env.nix`, which edits the
castellan of each lock that contains it
([Nix Image Build](./nix-image-build.md#python-environments-and-locks)).
castellan registers the keystoneauth session options for `[barbican]` and builds
the session of every Barbican call without them, so a key read whose Keystone
or Barbican stops answering waits out the kernel's retransmission limit, about
15 minutes (#1799). With the patch the session takes `[barbican] timeout`, which
the nova-operator and the cinder-operator render as `60`, and a timed-out call
raises `KeyManagerError`. With the option unset the session keeps
`timeout=None`, so the glance and barbican images, whose operators render no
`[barbican]`, behave as before. `test_castellan_barbican_session_bounded` in
`verify_nova.sh`, `verify_nova_compute.sh` and `verify_cinder.sh` runs
`assert_castellan_barbican_session_bounded` from `tests/lib/castellan.sh`: a key
read against a server that never answers raises `KeyManagerError` within 5 s
with `timeout = 1`, and the session is built with `timeout=None` without the
option. Upstream status: not submitted.

**Library patch:** the tempest image carries
`nix/lib/patches/keystone-tempest-plugin-0.22.0-register-test-cleanups.patch`,
which `nix/lib/python-env.nix` applies to the keystone-tempest-plugin 0.22.0 of
both tempest locks
([Nix Image Build](./nix-image-build.md#python-environments-and-locks)).
The plugin's RBAC and federation tests create objects with the system-admin
client, check that the persona under test cannot delete them, and register no
cleanup. One run of a keystone include list left 78 Keystone objects behind:
9 catalog services, 9 policies, 9 OAuth1 consumers, 9 regions, 9 global and
9 domain roles, 5 groups, 3 projects, 15 domains and 1 federation mapping
(#1840). The patch registers the missing cleanup at 17 places in 12 test files
and keeps every check the tests make. `IdentityV3RbacProtocolTests` also
deletes the domain Keystone creates for each of its identity providers.
`test_keystone_plugin_registers_cleanups` in `verify_tempest.sh` checks the 17
patched methods in the built image, and the
[Keystone leak check](../testing/tempest-test-infrastructure.md#keystone-leak-check)
fails a keystone run of the `tempest` job that leaves an object behind. Upstream
status: not submitted; #1840 tracks the patch.

**Library patches:** every service image, nova-compute and tempest included,
carries `nix/lib/patches/uwsgi-2.0.31-retry-write-poll-on-eintr.patch` and
`nix/lib/patches/uwsgi-2.0.31-flush-logs-under-threaded-logger-lock.patch`,
which `nix/lib/python-env.nix` applies to the uWSGI 2.0.31 source of every
lock before the build. On SIGTERM the master of an API container sends SIGHUP
to every worker to start the graceful shutdown
([Shutdown sequence](../keystone/keystone-crd.md#shutdown-sequence)). Upstream,
that signal ends the wait of a worker that writes a streamed response to a
slow client: the worker logs
`uwsgi_simple_wait_write_hook()/poll(): Interrupted system call` and
`OSError: write error`, and the client gets a short body, about 42 MB of a
128 MiB response read at 64 MiB/s. The patch retries the `poll()` after EINTR,
as the read wait in `core/reader.c` already does, and the response then
arrives whole. A client too slow for the HTTP router to flush its buffer
within about a second of the last worker's exit still loses the tail, because
the master SIGKILLs the router then (50 MB at 5 MB/s lost about 1.3 MB).
The second patch fixes the last lines of the container log. With
`--threaded-logger`, a master thread reads the log pipe into
`uwsgi.log_master_buf` and writes each line out. At exit, the atexit handler
`uwsgi_flush_logs` drains the pipe from the main thread: upstream, it
allocates a new buffer and reads without the thread's lock, so a line the
thread has read comes out as heap memory of the same length. In 40
start/SIGTERM cycles of the keystone image, 25 logs carried such a record, 24
of them in place of `gateway "uWSGI http 1" has been buried`; 31 logged
`goodbye to uWSGI.` twice and 2 not at all. The patch keeps the buffer and
drains under the lock, and 40 of 40 logs ended with both lines once.
`assert_uwsgi_graceful_shutdown` in `tests/lib/uwsgi.sh`, which the verify
scripts of keystone, glance, placement, barbican, neutron, cinder, nova and
horizon call, streams 128 MiB across SIGTERM and fails on a short body, the
EINTR line, a `goodbye to uWSGI.` count other than one, or a log byte outside
printable ASCII, tab and newline. Upstream status: not reported; #1635 tracks
both patches. `assert_uwsgi_max_fd` in the same file starts the image's uwsgi
with `--max-fd 65536` and an HTTP router at 368 MiB under three open-files
limits: the host's `fs.nr_open` and 1024:524288, where uWSGI has to detect
65536, and 1024:4096, where it has to log `setrlimit(): Operation not
permitted` once and keep 1024. In every case the container has to run without
an OOM kill
([open-files limit](../keystone/keystone-crd.md#open-files-limit)).

### keystone

**Location:** `images/keystone/image.nix`, built from the lock
`nix/locks/<release>/keystone/` ([Nix Image Build](./nix-image-build.md#service-images))

The venv holds keystone with its `ldap` extra and uwsgi from the base pins
of `nix/base-requirements.txt`. pyproject.nix generates no PBR `wsgi_scripts`, so `image.nix` writes the
uWSGI entry script `/var/lib/openstack/bin/keystone-wsgi-public`; its callable
matches the `wsgi_scripts` entry of keystone's `setup.cfg`. The
keystone-operator launches uWSGI with `--wsgi-file` on that path.

**Runtime packages:** none beyond the venv. python-ldap brings `libldap` and
`libsasl` in its closure. The image carries no Apache module, because keystone
runs under uWSGI.

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (`gcc`, `cc`, `uv` and `python3-config` are not on `PATH`, and
  `/nix/store` holds no compiler, binutils or uv package)
- Virtualenv at `/var/lib/openstack` with all Keystone dependencies
- `keystone-manage` CLI available via `PATH`

**Build and verify:**

```bash
nix build .#keystone-2026_1-image && ./result | docker load
bash tests/container-images/verify_keystone.sh keystone:2026.1
```

**OCI labels:** the five labels of
[Labels and reproducibility](./nix-image-build.md#labels-and-reproducibility);
`org.opencontainers.image.version` is the keystone ref of the lock.

**Source patch:**
`patches/keystone/2026.2/0001-expand-implied-roles-in-linear-time-and-look-up-each-role-once.patch`
and its 2026.1 twin
`patches/keystone/2026.1/0001-expand-implied-roles-in-linear-time-and-look-up-each-role-once.patch`
remove the two costs of listing effective role assignments in
`keystone/assignment/core.py` (issue #1459). `add_implied_roles` checks
every implied ref against a list of the refs it has already expanded, so
its time grows with the square of the result: 0.22 s for 4,000 member
assignments that each imply reader, in the published images of both
releases. `_strip_domain_roles` then calls `get_role` once per resulting
assignment, which is two SQL statements each when no cache answers. The
listing backs `GET /v3/role_assignments?effective`,
`GET /v3/users/{user_id}/projects`, `GET /v3/auth/projects` and
`GET /v3/auth/domains`, and `add_implied_roles` also runs in every token's
role resolution. Keystone caches the computed assignments until the next
role grant, project change or group membership change flushes them, and
CobaltCore OpenStack creates role assignments from namespace orders (#1329), so
their number grows with every tenant. The patches keep the checked refs as
a set of hashable keys, which takes the 4,000 assignments to 0.017 s with
the same output in the same order, and call `get_role` once per distinct
role ID of a listing, where upstream calls it once per assignment.
`get_role` reads through the role cache, which a role grant does not flush,
and resolves an ID the way MariaDB does, without regard to letter case; a
role that does not exist still raises `RoleNotFound`. A first version read
the roles with one `list_roles_from_ids` call, which no cache answers, so a
validation that recomputes its roles made two SQL statements where upstream
reads the role cache; under the `cold-role-cache` profile of the
`keystone-pressure` job its validate p50 was 8 to 13 % above `main`'s in
both releases. No existing upstream test moves; the patches add eight tests
to `ImpliedRoleTests` in `keystone/tests/unit/assignment/test_backends.py`
for the expansion order through a cycle, the empty inputs, the
`NotImplemented` and lookup-error paths, the lookups of an effective
listing, the unknown role and the lookup once per spelled role ID.
`test_implied_role_patch_applied` in `tests/container-images/verify_keystone.sh`
counts the ref comparisons and role lookups in the built image. The patches
need no operator configuration and reach the image as the
[glance](#glance) section describes. Upstream status: not yet proposed.
They retire once a keystone tag carries the change, which
`.claude/skills/add-image-patch/scripts/check-image-patches.sh --apply`
reports as reverse-applying.

`patches/keystone/2026.1/0002-fix-clock-race-in-totp-previous-windows-tests.patch`
and its 2026.2 twin are test-only. Three tests of `TestAuthTOTP` in
`keystone/tests/unit/test_v3_auth.py` build a passcode for a time derived from
the current time and only then stop the clock with `TimeFixture()`, which reads
the current time again. The TOTP plugin accepts the window of the stopped clock
and `[totp] included_previous_windows` windows before it, so a 30-second window
boundary between the two reads makes the passcode one window too old. The test
then fails with "Bad response: 401 UNAUTHORIZED (not 201)", as
`test_with_passcode_in_previous_windows_default` did once in
`test-service-images (keystone, 2026.1)` on 2026-10-24. The two previous-windows
tests now stop the clock at the instant they derived the passcode's time from,
and `test_with_passcode_no_previous_windows` stops it before it builds the
passcode; the assertions are unchanged. The patch changes nothing at runtime.
Upstream status: proposed as
[openstack/keystone change 1012064](https://review.opendev.org/c/openstack/keystone/+/1012064).

**Source patch:**
`patches/keystone/2026.1/0003-answer-unexpected-errors-instead-of-dropping-the-connection.patch`
and its 2026.2 twin
`patches/keystone/2026.2/0003-answer-unexpected-errors-instead-of-dropping-the-connection.patch`
make the Flask application answer every exception a view raises (issue #1610).
Upstream `keystone/server/flask/application.py` sets `PROPAGATE_EXCEPTIONS=True`
and registers error handlers only for keystone's own exceptions and `TypeError`.
While the database is unreachable, `POST /v3/auth/tokens` raises oslo.db's
`DBConnectionError`, which leaves the application and reaches uWSGI, and uWSGI
writes no response. The bare `--http-keepalive` of the keystone-operator's
command then holds an HTTP/1.1 client until the router's 60-second socket
timeout. In the e2e-chaos-random run of #1607
([run 41903435759](https://github.com/C5C3/cobaltcore/actions/runs/41903435759))
Keystone logged `POST /v3/auth/tokens => generated 0 bytes ... (HTTP/1.1 500)`,
and a starting nova-compute saw the connection closed 60 seconds later; nova
patch 0004 (#1609) keeps nova-compute running through that. The patches register a
handler for `Exception` that answers `DBConnectionError` with `503 Service
Unavailable` and every other unexpected exception with a JSON 500 that carries a
generic message. Werkzeug's own HTTP errors, such as an unrouted path's 404, keep
the answer werkzeug renders. Token validation already answers a JSON 500
through `middleware_exceptions` in `auth_context.py`; the patches make it answer
a lost database with 503 as well, so one outage has one status, the one
keystoneauth retries when a caller sets `status_code_retries`. The 503 is
`exception.ServiceUnavailable`, which keystone
30.0.0 defines (upstream commit 0e2166742f) and the 2026.1 patch backports
unchanged. No existing upstream test moves; the patches add four tests of
`TestKeystoneFlaskUnexpectedErrors` in
`keystone/tests/unit/server/test_keystone_flask.py` and two tests of
`AuthContextMiddlewareTest` in `keystone/tests/unit/test_middleware.py`.
`test_lost_database_patch_applied` in `tests/container-images/verify_keystone.sh`
runs the operator's uWSGI command against a database address that refuses
connections and asserts the 503 within ten seconds. The patches need no
operator configuration. Upstream status: not yet proposed.

**Source patch:**
`patches/keystone/2026.1/0004-retry-login-writes-that-conflict-with-a-concurrent-login.patch`
and its 2026.2 twin
`patches/keystone/2026.2/0004-retry-login-writes-that-conflict-with-a-concurrent-login.patch`
retry five writes on the login path that a concurrent login of the same user
changed first (issue #1739). Upstream reads a row and writes it in a
transaction of its own, without a retry, in `set_last_active_at` (the first
login of a UTC day), `_record_failed_auth` (every wrong password) and
`_reset_failed_auth` (the first good login after a wrong one). A federated
login with mapped groups does the same in `add_user_to_group_expires` and
`cleanup_stale_group_memberships`. Since the mariadb-operator chart 26.10.2
(#1243), a fresh database runs MariaDB 12.3.3 with
`innodb_snapshot_isolation=ON`. The second of two such transactions then fails
with error 1020 ("Record has changed since last read"), which oslo.db raises as
`DBConsistencyError`, a subclass of `DBDeadlock`, and `POST /v3/auth/tokens`
answers 500. In
[run 43608252970](https://github.com/C5C3/cobaltcore/actions/runs/43608252970),
7 of 16 `keystone-pressure` runs stopped on that 500 while they primed their
token pool with eight concurrent logins. A Docker rig with `mariadb:12.3.3`
let eight threads call one method for one user at the same time, 160 calls in
20 rounds. The published 2026.1 image failed 121 calls of `set_last_active_at`,
105 of `_record_failed_auth`, 34 of `_reset_failed_auth`, 80 and 78 of
`add_user_to_group_expires` (a renewal, a group added again) and 76 of
`cleanup_stale_group_memberships`. It also counted only 55 of the 160 failed
logins. With the patches no call failed, and 160 of 160 failed logins were
counted. The patches add `retry_on_write_conflict`, one
`oslo_db.api.wrap_db_retry(retry_on_deadlock=True)` instance, to
`keystone/common/sql/core.py` and put it on the five methods. A retry opens a
new transaction and reads what the other login committed. The first wait is
0.05 s, each later one a random time below a bound that doubles from 0.1 s and
is capped at 1 s, and `WRITE_CONFLICT_MAX_RETRIES = 10` limits the waits of one
call to 6.55 s. oslo.db's default first wait of 1 s would hold one of the two
uWSGI workers of a keystone-operator pod for a second per collision. A retry
logs `Performing DB retry for function ...` at DEBUG only. When the retries run
out, oslo.db logs `DB exceeded retry limit.` with the traceback at ERROR, and
patch 0003 answers a JSON 500. `DBConnectionError`, `DBDuplicateEntry` and
every other error are not retried. On a server that does not raise the
conflict (MariaDB 11.4, or `innodb_snapshot_isolation=OFF`), concurrent failed
logins are still under-counted, as before: the rig counted 60 of 160 on
MariaDB 11.4.13. No existing upstream test moves; the patches add the helper
`conflicting_writes` to `keystone/tests/unit/utils.py` and twelve tests to
`ShadowUsersBackendTests`, `LockingOutUserTests` and `FederatedGroupCacheTest`.
In three of them another login commits its write first, and the retry reads
that write.
`test_login_write_retry_patch_applied` in
`tests/container-images/verify_keystone.sh` makes the first write transaction
of each method raise `DBDeadlock` in the built image and asserts that the
method opens a second one. The patches need no operator configuration.
Upstream status: not yet proposed.

**Source patch:**
`patches/keystone/2026.1/0005-judge-a-world-readable-key-repository-by-its-key-files.patch`
and its 2026.2 twin
`patches/keystone/2026.2/0005-judge-a-world-readable-key-repository-by-its-key-files.patch`
make Keystone warn about a world-readable key repository only when a key in it
is readable by others (issue #1786). Upstream
`FernetUtils.validate_key_repository` in `keystone/common/fernet_utils.py` logs
`key_repository is world readable: <path>` when the key directory has the
`S_IROTH` or `S_IXOTH` bit, and never looks at a file. `load_keys` calls it on
every token issue, every uncached token validation and every credential
encryption or decryption. The kubelet creates the mount point of a Secret
volume with mode `1777`, adds the setgid and group bits under `fsGroup`, and
applies `defaultMode` to the files only. Measured on 2026-11-17 in a kind
cluster, the API pod the keystone-operator renders (`fsGroup: 42424`,
`defaultMode: 0400`) has a key directory of `3777 root:42424` and key files of
`0440 root:42424`. Secret keys mounted one level down through `items[].path`
give a `2755` directory, and the `emptyDir` key path of the rotation CronJob is
`2777 root:42424` with `0400` and `0600` keys. Without `fsGroup` and with the
default mode, the directory is `1777 root:root` and the keys are
`0644 root:root`. No pod spec reaches a directory mode the upstream check
accepts, so every key load of every Keystone pod logged the warning. Three
replicas wrote about 967,000 such lines in 24 hours, although their keys were
readable only by the openstack group. The patches add `_has_world_readable_key`,
and `validate_key_repository` warns only when the directory is open to others
and a regular file in it has the `S_IROTH` bit. `os.stat` follows the key links
of a Secret volume, so the projected file's mode counts. An entry `os.stat`
cannot resolve is skipped and logged at `DEBUG`: a file that disappears between
`os.listdir` and `os.stat`, as during a rotation or the kubelet's `..data`
swap, and a link loop or a link into a directory Keystone cannot search, which
`load_keys` skips as well. The message text, the return value and the error for
a repository Keystone cannot access are unchanged. No existing upstream test
moves, because the key repository fixture is a `0700` directory and
`test_cli.py` mocks the check. The patches add nine tests to
`FernetUtilsTestCase` in `keystone/tests/unit/common/test_utils.py`: a `0755`
directory with a `0400` key, the same in the kubelet's `..data` layout, with a
`0644` key, with a `0644` `0.tmp` beside a `0400` key, an empty one, one with a
dangling key link and one with a link loop, a `0700` directory with a `0644`
key, and a missing directory. `test_key_repository_mode_patch_applied` in
`tests/container-images/verify_keystone.sh` asserts in the built image that a
`0400` key in a `0755` directory with the `..data` layout logs nothing and a
`0444` key logs the warning.
The patches keep the warning silent only for keys that are not readable by
others, which the keystone-operator renders with `defaultMode: 0400` on the key
volumes and `fsGroup: 42424` on the pod.
Upstream status: not yet proposed.

**Source patch:**
`patches/keystone/2026.1/0006-report-truncation-when-max-db-limit-caps-a-list.patch`
and its 2026.2 twin
`patches/keystone/2026.2/0006-report-truncation-when-max-db-limit-caps-a-list.patch`
carry upstream change 1001033 unchanged, so that a list cut at
`[DEFAULT] max_db_limit` reports the cut (issue #1842). The twins differ in their
`Applies to` line only. Upstream `list_users` and `list_groups` in
`keystone/identity/backends/sql.py` and `list_projects` in
`keystone/resource/backends/sql.py` read at most `Hints.get_limit_or_max()` rows.
That is `max_db_limit` (default 1000) when the request carries no `limit` and no
`list_limit` applies, and the drivers set the truncation flag only when the
request set a limit. `GET /v3/users`, `/v3/groups`, `/v3/projects` and
`/v3/domains` without `limit` therefore answer the first 1,000 entries with
`links.next` null and no `truncated` key. On 2026-11-21 in the playground
cluster (2026.1, keystone 29.0.0), such requests returned 1,000 of 3,260 users
and 1,000 of 1,923 projects. The patches compare the number of rows a query
returned with the limit it used, so a cut list carries `truncated: true` and a
`links.next` with `marker` and `limit`. A client that follows `links.next`, as
gophercloud's pagers do, reads the whole collection in pages of `max_db_limit`
rows, one bounded query per page. A client that sends one GET and does not
follow `links.next` still gets one page. A list of `max_db_limit` rows is
reported as cut and its next page is empty, because the drivers compare with
`>=`, as they already do for a requested `limit`. A walk over `links.next` sends
the id of the previous page's last entry as `marker`, and the patches keep
upstream's answer to a marker whose row is gone: 404 `MarkerNotFound`. If that
entry is deleted between two requests, the next page fails. gophercloud's
`Pager.AllPages` then returns the error without the pages it read, and the
client lists again from the start. Before the patches an unpaged list answered one page
and could not meet this race. No existing upstream test moves; the patches add
`test_list_no_limit_capped_by_max_db_limit` and
`test_list_no_limit_below_max_db_limit` to `PaginationTestCaseBase` in
`keystone/tests/unit/test_v3.py`, which the domain, project, user and group
pagination classes of `keystone/tests/unit/test_v3_resource.py` run. The
upstream release note travels with them, so the patches reverse-apply as a
whole once a tag carries the change. `test_list_truncation_patch_applied` in
`tests/container-images/verify_keystone.sh` drives the three list methods of the
built image against an in-memory SQLite database with `max_db_limit = 3`. The
patches need no operator configuration, because the keystone-operator renders
neither `max_db_limit` nor `list_limit`. Upstream status: proposed as
[openstack/keystone change 1001033](https://review.opendev.org/c/openstack/keystone/+/1001033).

**Source patch:**
`patches/keystone/2026.1/0007-retry-limit-writes-that-conflict-with-a-concurrent-request.patch`
and its 2026.2 twin
`patches/keystone/2026.2/0007-retry-limit-writes-that-conflict-with-a-concurrent-request.patch`
retry five limit writes that conflict with a concurrent request (issue #1915).
The twins differ in their `Applies to` line, and in the `index` line and the
four hunk offsets of `keystone/limit/backends/sql.py`, because keystone 30.0.0
changed two helper methods of that file. Upstream `_delete_project` in
`keystone/resource/core.py` first commits the delete of the project row. Its
last clean-up is `delete_limits_for_project`, which runs a `SELECT` and a
`DELETE` by `project_id` in one transaction without a retry. The table `limit`
has no index on `project_id`, so the `DELETE` reads every row. On MariaDB
12.3.3 with `innodb_snapshot_isolation=ON` it fails with error 1020 when
another transaction inserted, updated or deleted a limit of any project after
the `SELECT`. `DELETE /v3/projects/{id}` or `DELETE /v3/domains/{id}` then
answers 500, although the project row is already gone, and a repeated `DELETE`
of the project answers 404. The limits of the project stay, and the token cache
is not invalidated. A domain whose own clean-up fails also keeps its stored
configuration options and its registration. The playground cluster (2026.1,
keystone 29.0.0) answered one project delete and three domain deletes this way
from 2026-11-28 to 2026-11-30, all four during the nightly Tempest run. A
Docker rig with `mariadb:12.3.3` deleted 300 projects without limits while two
threads wrote limits of other projects. The published 2026.1 image failed 30 of
these deletes and the published 2026.2 image 35. In the same rig, eight threads
made one write to the same row at the same time, 160 calls per method in 20
rounds. On the published 2026.1 and 2026.2 images, 118 and 104 calls of
`update_registered_limit` failed, 84 and 80 of `delete_registered_limit`, 118
and 104 of `update_limit`, 85 and 80 of `delete_limit`, and 78 and 77 of
`delete_limits_for_project`. With the patches no project delete failed, and no
call had a database error. The patches put `retry_on_write_conflict` of patch
0004 on these five methods of `UnifiedLimit` as the outermost decorator. A
retry opens a new transaction and reads what the other request committed.
`update_registered_limit` and `delete_registered_limit` look again for limits
that reference the registered limit, and a new one answers 403. Both methods
answer 404 when the row is gone, and so do `update_limit` and `delete_limit`.
`update_limit` writes only the truthy values of its own request, so the last
writer wins per column. `delete_limits_for_project` deletes the limits of the
project as committed, including one created meanwhile, and returns each id
once. The waits, the retried errors and the log lines are those of patch 0004
above. The waits between the attempts of one call total 6.55 s at most. The
attempts take additional time, and the call holds one uWSGI worker throughout.
An attempt can also wait for a row lock. The `DELETE` of the clean-up reads
every row, so it waits for an uncommitted write to a limit of any project. With
the operator default `read_timeout=10`, the first lock wait that reaches about
10 s ends the call with `DBConnectionError`, which is not retried. Shorter lock
waits can still add up over the retries. When `innodb_lock_wait_timeout` (50 s
by default) is shorter than `read_timeout`, or `connection_parameters` sets no
`read_timeout`, the lock wait ends with error 1205, which is retried. When each
attempt ends that way after one lock wait, the lock waits and the waits between
the attempts add up to eleven times the lock wait timeout plus 6.55 s at most
(556.55 s at 50 s). The worker then ends the request with a 500, but the client
may have stopped waiting. Through Envoy Gateway, the identity route keeps
Envoy's default request timeout of 15 s, and the client gets a 504 (see
[HTTPRoute resource mapping](../keystone/keystone-crd.md#httproute-resource-mapping)).
On a direct connection to uWSGI, its HTTP router closes the connection without
a response after 60 s without data, because the operator sets no
`--http-timeout`. Neither limit stops the worker. A repeated `DELETE` of the
project can answer 404 while the first clean-up is still running. If
`spec.uwsgi.harakiri` is set and expires first, uWSGI kills the worker and the
request gets no 500. With `mariadb:12.3.3`, a lock wait timeout of 2 s and a
locked limit of another project, the clean-up of a project without limits
failed after 2.00 s on the published 2026.1 image and after 26.94 s with the
patch. Over HTTP, with the same lock, a lock wait timeout of 10 s,
`read_timeout=60` and the uWSGI command of the operator, the client got a 504
after 15.00 s through Envoy 1.39.5 without a route timeout, and an empty reply
after 60.27 s on a direct connection. In both runs a `DELETE` repeated after
5 s answered 404, and the worker logged the 500 after 116 s. See
[Database socket timeouts](../../guides/advanced-configuration.md#database-socket-timeouts)
for `read_timeout` and `connection_parameters`. A domain delete calls the
clean-up once per project of the domain and once for the domain. When the
retries run out, the request answers 500. A project or domain delete then
leaves the state described above. `create_registered_limits` and
`create_limits` insert rows without changing any, and stay without a retry. The
`DELETE` still reads every row, so it still conflicts with concurrent limit
writes and is retried. `Manager.update_limit` calls `check_limit` before it
calls the backend, and a retry does not repeat that check. No existing upstream
test moves; the patches add nineteen tests to `SqlRegisteredLimit` and
`SqlLimit` in `keystone/tests/unit/test_backend_sql.py`.
`test_limit_write_retry_patch_applied` in
`tests/container-images/verify_keystone.sh` makes the first write transaction
of each method raise `DBDeadlock` in the built image and asserts that the
method opens a second one. The patches need no operator configuration.
Upstream status: not yet proposed.

### horizon

**Location:** `images/horizon/image.nix`, built from the lock
`nix/locks/<release>/horizon/`

The `horizon===` pin in `upper-constraints.txt` is stripped before the lock is
resolved (see [Constraint Overrides](#constraint-overrides)). Three parts of
the image are horizon's own:

- The static assets are built with the image. A derivation copies
  `openstack_dashboard` out of the venv into a writable tree, replaces
  `local/local_settings.py` with build-time settings, and runs
  `collectstatic --noinput` and `compress --force` (django-compressor offline
  compression). The assets are written to `/var/lib/openstack/horizon-static`
  with the offline manifest at `dashboard/manifest.json`. The build-time settings use
  the in-process cache backend: horizon wraps the Angular template-cache
  preloads in a cache block (`horizon/_scripts.html`), and with an unreachable
  Memcached django-compressor skips that block and every page render fails at
  runtime with `OfflineGenerationError`
- The packaged `openstack_dashboard/local/local_settings.py` is a link to
  `/etc/openstack-dashboard/local_settings.py`, where the horizon-operator
  mounts the rendered Django settings ConfigMap. The image creates
  `/etc/openstack-dashboard/`, owned by root; the link dangles until the
  ConfigMap is mounted
- `/etc/mime.types` links to the MIME table of the `mailcap` package. uWSGI's
  `--static-map` reads it to set the `Content-Type` of every static asset.
  Without it uWSGI sends the assets untyped, and a browser does not render an
  untyped SVG, so the logos on the login page and in the header stay empty.
  `test_static_assets_typed` in `tests/container-images/verify_horizon.sh`
  starts uWSGI with that mapping and asserts `image/svg+xml` for the splash
  logo and `text/css` for a compressed stylesheet

The venv holds horizon with the one `pip_packages` entry of
`releases/<release>/extra-packages.yaml`: `oslo.log`, pinned in
`upper-constraints.txt`. The horizon-operator names
`oslo_log.formatters.JSONFormatter` in the rendered `LOGGING` settings when
`spec.logging.format` is `json`. Horizon 27.0.0 (2026.2) dropped
`python-neutronclient` and with it the only package that installed
`oslo.log`, so both releases declare it. `test_oslo_log_json_formatter_importable`
in `tests/container-images/verify_horizon.sh` imports the formatter in the
built image.

**Runtime packages:** `mailcap`, for its `/etc/mime.types`; the pymemcache
session-cache client and uwsgi come from the base pins of
`nix/base-requirements.txt`.

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (`gcc`, `cc`, `uv` and `python3-config` are not on `PATH`, and
  `/nix/store` holds no compiler, binutils or uv package)
- Serves via uWSGI loading `openstack_dashboard.wsgi` directly (the module ships
  `application`) — no hand-written wsgi script, and static assets are served through
  `uwsgi --static-map /static=/var/lib/openstack/horizon-static`
- i18n message catalogs are not compiled (`compilemessages` needs gettext at build
  time); the dashboard renders in English. Deferred until a locale requirement lands

**Unit tests:** horizon ships no `.stestr.conf`, and its Django suite runs
under pytest. `nix/lib/service-tests.nix` branches on `.stestr.conf` presence
and delegates to horizon's upstream `tools/unit_tests.sh` driver in the pytest
path, without a database. Horizon 27.0.0 (2026.2) no longer ships that driver,
so for it the run calls pytest four times the way that tag's `tox.ini` does,
once per project with its own Django settings module (`openstack_auth`,
`horizon`, `openstack_dashboard` and its plugin tests).

**Source patch:**
`patches/horizon/2026.1/0001-check-the-service-catalog-before-the-rbac-policies-panel-asks-neutron.patch`
and its 2026.2 twin
`patches/horizon/2026.2/0001-check-the-service-catalog-before-the-rbac-policies-panel-asks-neutron.patch`
make the RBAC Policies panel read the token's service catalog before it asks
Neutron (issue #1706). Upstream `RBACPolicies.allowed()` in
`openstack_dashboard/dashboards/admin/rbac_policies/panel.py` asks Neutron for
its `rbac-policies` extension whenever
`OPENSTACK_NEUTRON_NETWORK['enable_rbac_policy']` is true (the default).
Horizon's `horizon_nav` template tag calls the panel's `can_access()`, and with
it `allowed()`, on every page that renders the sidebar. When the catalog has no
network service, the probe raises `ServiceCatalogException`, and the panel logs
"Call to list enabled services failed. This is likely due to a problem
communicating with the Neutron endpoint. RBAC Policies panel will not be
displayed." at ERROR. The sidebar template then hides the panel anyway, because
the panel requires the `openstack.services.network` permission. A ControlPlane
without `spec.services.neutron` hits this, and so does any Horizon CR against a
Keystone whose catalog has no network service. On such a ControlPlane, 720
logins an hour produced about 2,160 of these lines an hour. The patches add one
operand, `request.user.has_perms(self.permissions)`, between the setting and
the probe. It reads the catalog stored with the session and makes no network
call. It is also the check the sidebar template applies, so the panel stays
visible to every user who sees it upstream. A Neutron that is in the catalog
and does not answer still logs the line. No existing upstream test moves; the patches add four
tests of `RBACPoliciesPanelTests` in
`openstack_dashboard/dashboards/admin/rbac_policies/tests.py`:
`test_allowed_without_network_service_skips_the_probe`,
`test_allowed_with_network_service_asks_neutron`,
`test_allowed_logs_when_the_probe_fails` and
`test_allowed_with_the_setting_off_skips_the_probe`.
`test_rbac_policies_panel_checks_catalog_first` in
`tests/container-images/verify_horizon.sh` calls `allowed()` in the built image.
It asserts that a catalog without a network service answers `False` without an
ERROR record, and that a catalog with one asks Neutron once. The patches need
no operator configuration. Upstream status: not yet proposed.

**Source patch:**
`patches/horizon/2026.1/0002-add-a-request-timeout-for-the-keystone-and-service-clients.patch`
and its 2026.2 twin
`patches/horizon/2026.2/0002-add-a-request-timeout-for-the-keystone-and-service-clients.patch`
give every Keystone and service client of the dashboard a request timeout
(#1799). Upstream Horizon has no such setting: `openstack_auth.utils.get_session`
and the dashboard's Keystone, Placement, Neutron, Nova and Cinder clients are
built without a timeout, and glanceclient falls back to its own 600 seconds. A
service that stops answering holds the uWSGI process serving the page for the
kernel's retransmission limit, about 15 minutes. The patches add
`OPENSTACK_REQUEST_TIMEOUT`, `None` by default, to `openstack_auth/defaults.py`
and `openstack_dashboard/defaults.py`. `get_session` passes it as `timeout`
unless the caller gave one, and every session and client constructor passes it
as `timeout`. The Glance client gets the argument only when the setting is not
`None`, because glanceclient takes no `None`. The 2026.1 patch also covers the
neutronclient of 25.7.0, and the 2026.2 patch the second Nova session
(`computeclient`) of 27.0.0. The horizon-operator renders
`OPENSTACK_REQUEST_TIMEOUT = 30`; Django ignores a setting no code reads, so the
key is inert against an image without the patch. No upstream test pins the
constructor arguments, so the patches add `GetSessionTimeoutTestCase` to
`openstack_auth/tests/unit/test_utils.py` and one test class per client module
under `openstack_dashboard/test/unit/api/`, a new `test_placement.py` included,
each with the setting at a number and at `None`.
`test_request_timeout_reaches_every_client` in
`tests/container-images/verify_horizon.sh` sets the setting to 7 in the built
image, asserts the `timeout` of `get_session()` and of every patched constructor,
then repeats with `None` and asserts that the Glance client gets no `timeout`
argument. Upstream status: not yet proposed.

**Source patch:**
`patches/horizon/2026.1/0003-warn-when-the-session-cookie-exceeds-the-size-a-browser-keeps.patch`
and its 2026.2 twin
`patches/horizon/2026.2/0003-warn-when-the-session-cookie-exceeds-the-size-a-browser-keeps.patch`
report a session cookie that a browser discards (#1845). Upstream Horizon
checks the size of a signed-cookie session on the request side only:
`HorizonMiddleware` sums the cookies a request sends and logs
`Total Cookie size ...` once they reach 4093 bytes. A browser discards a
cookie over its limit, so the request after the login carries no session
cookie and the check never runs. The user sees a login that answers with a
redirect and a login page that comes back without a reason, and Horizon logs
nothing. With 71 services in the Keystone catalog, the login set a
`sessionid` cookie of 4903 to 4919 bytes in both images. The patches add
`horizon.middleware.SessionCookieSizeMiddleware` and list it in `openstack_dashboard/settings.py` directly before Django's
`SessionMiddleware`. `SessionMiddleware` sets the session cookie when the
response passes through it, and `HorizonMiddleware` sits further in, so only a
middleware listed before it sees the cookie. While the signed-cookie store is in
use and the length of the session cookie's name plus the length of its value
reach `SESSION_COOKIE_MAX_SIZE` (4093), the middleware logs this line at ERROR
from the logger `horizon.middleware.session_cookie_size`:
`Session cookie for user_id: <id> is <n>B >= 4093B. A browser discards a cookie of this size, so the session is lost. You need to configure server-side sessions instead of cookie-based sessions: https://docs.openstack.org/horizon/latest/admin/sessions.html`.
The same response sets the `logout_reason` and `logout_status` cookies, and the
login page shows this message in its red alert box:
`Your session is too large for a browser cookie and the login cannot complete. Contact your administrator.`
The response is otherwise unchanged, so a client that keeps the cookie stays
logged in and only the log line appears. A Horizon CR that replaces `MIDDLEWARE`
through `spec.extraConfig` has to list
`horizon.middleware.SessionCookieSizeMiddleware` before `SessionMiddleware`
itself. No upstream test lists the production `MIDDLEWARE`, and the test
settings do not load the new entry, so no upstream test moves. The patches add
the twelve tests of `SessionCookieSizeMiddlewareTests` in
`horizon/test/unit/middleware/test_session_cookie_size.py`.
`test_session_cookie_size_is_announced` in
`tests/container-images/verify_horizon.sh` asserts that the built image lists
the middleware directly before `SessionMiddleware`. It then asserts that a
small session sets no reason cookie and logs nothing, that a large one sets
both cookies and logs one ERROR record with its size, and that the login page
shows the message in its `alert-danger` box once the session cookie is gone.
The patches need no operator configuration. Upstream status: not yet proposed.

**Source patch:**
`patches/horizon/2026.1/0004-do-not-touch-the-cache-while-simultaneous-sessions-are-allowed.patch`
and its 2026.2 twin
`patches/horizon/2026.2/0004-do-not-touch-the-cache-while-simultaneous-sessions-are-allowed.patch`
keep `SimultaneousSessionsMiddleware` off the cache unless
`SIMULTANEOUS_SESSIONS` is `disconnect` (#1847). Upstream Horizon lists the
middleware for every request, and `_process_request` in
`horizon/middleware/simultaneous_sessions.py` reads `user_pk_<pk>_restrict`
from `caches['default']` and writes the session key back under that key,
whatever the setting says. Only the `disconnect` branch reads the entry. The two
calls cost a Memcached round trip each: with Memcached delayed by 100 ms, the
p50 of `GET /auth/login/` went from 23 ms to 921 ms and that of
`POST /auth/logout/` from 4 ms to 304 ms (C5C3/playground#165). With Django's
signed-cookie store the session key is the session cookie itself. That cookie
is signed and decodes without `SECRET_KEY`, so the session cookie of every
logged-in user, Keystone token included, sits in the shared Memcached for
`SESSION_TIMEOUT`, readable by any client of that Memcached. The patches return
at the top of `_process_request` unless the setting is `disconnect`. Upstream
documents `allow` and `disconnect`, and only `disconnect` uses the entry, so
the guard skips the cache for every other value too. `disconnect` keeps both
calls and the stored session key. Together with the per-process
`template_fragments` alias the horizon-operator renders, the login page makes
no Memcached call. The two upstream tests of
`horizon/test/unit/middleware/test_simultaneous_sessions.py` stay unchanged,
and the patches add four there: `test_allow_leaves_the_cache_alone`,
`test_unknown_value_leaves_the_cache_alone`,
`test_disconnect_records_the_session_key` and
`test_allow_passes_the_request_on`. `test_login_page_makes_no_memcached_call`
in `tests/container-images/verify_horizon.sh` requests the login page of the
built image with the `CACHES` the operator renders, against a listener on
`127.0.0.1:11211` that records every Memcached command. It asserts that a set
and a get reach the listener, that two login page requests record no command,
and that one request under `SIMULTANEOUS_SESSIONS = "disconnect"` records the
get and the set of `user_pk_None_restrict`. The patches need no operator
configuration. Upstream status: not yet proposed.

**Build and verify:**

```bash
nix build .#horizon-2026_1-image && ./result | docker load
bash tests/container-images/verify_horizon.sh horizon:2026.1
```

### glance

**Location:** `images/glance/image.nix`, built from the lock
`nix/locks/<release>/glance/`

The operator runs the API under uWSGI on every supported release with the
hand-shipped `/var/lib/openstack/bin/glance-wsgi-api` entry script, which
`image.nix` installs from `images/glance/glance-wsgi-api` with mode 0555 (the
path the glance-operator's `--wsgi-file` flag references). Glance's stock
module path (`glance.wsgi.api:application`) is unusable under the operator's
config layout: `wsgi_app.init_app()` ignores `sys.argv` (and so uWSGI's
`--pyargv`) and reads only `$OS_GLANCE_CONFIG_DIR/glance-api.conf`, so the shim
redirects config discovery to the two mounted `--config-dir` roots instead.

The venv holds glance with the two `pip_packages` of
`releases/<release>/extra-packages.yaml`: `glance_store[s3]` (the S3 store
driver's extra is defined by `glance_store`; it pulls `boto3`,
`botocore` and `s3transfer`, all pinned in `upper-constraints.txt`) and
`lhafile` (optional LHA-archive support for the `image_decompression`
image-import plugin, pinned in `overrides/<release>/constraints.txt`). Its
`glance-api` and `glance-manage` console scripts come from `setup.cfg`.

The image stays config-free: the glance-operator mounts `glance-api.conf`,
`glance-api-paste.ini`, and policy, and provides the staging/tasks paths as
`emptyDir` mounts.

**Runtime packages:**

| Package | Purpose |
| --- | --- |
| `qemu-utils` | `qemu-img`, which the `image_conversion` image-import plugin runs on the staged image (`qemu-img info`, `qemu-img convert`) |
| `rados`, `rbd` | The modules of `nix/pkgs/ceph-bindings.nix`. `glance_store/_drivers/rbd.py` imports both behind a guard, and `configure_add` raises `BadStoreConfiguration` ("The required libraries(rbd and rados) are not available") without them. The store runs no `ceph` or `rbd` binary, so the image carries no ceph CLI |

**Ceph bindings in the virtualenv:** the Ceph bindings have no PyPI wheels.
`nix/pkgs/ceph-bindings.nix` builds the two extension modules for Python 3.12
from the ceph source of `nixpkgs-images`, against its `librados` and `librbd`.
`nix/lib/service-image.nix` puts their directory at
`/var/lib/openstack/ceph-bindings` and writes `ceph-bindings.pth` with that
single line into the venv's own `site-packages`. The venv's `bin/python` pins
`sys.prefix` to the venv's store path, so the `.pth` has to live in the venv
itself. Python's `site` module appends the directory to `sys.path`, and `rados`
and `rbd` resolve. The cinder image carries the same two modules.

**How a patch reaches the image:** `hack/nix-lock.sh` lists every
`patches/<service>/<release>/*.patch` in the `patches` array of the lock's
`sources.json`, and `nix/lib/python-env.nix` applies them with
`pkgs.applyPatches` to the fetched source before the venv and the unit tests
are built from it. Adding or retiring a patch is followed by `make nix-lock`;
`nix-lock-check` fails until the lock names the new set. A patch keeps its
`Applies-to` line and its assertion in the verify script.

**Source patch:**
`patches/glance/2026.1/0001-normalize-scheme-prefixed-s3-host-in-location-repair.patch`
strips the `http://` or `https://` prefix of `s3_store_host` in
`_construct_s3_url` (`glance/common/store_utils.py`).
Upstream's S3 credential-rotation repair, `_update_s3_location_and_store_id`,
compares every S3 image location against a URL that function builds from the
raw option value. The location URLs the S3 driver stores carry only the bare
authority, because `Store._set_url_prefix` and `StoreLocation` strip the prefix,
so the two never match when the option has one. The glance-operator always
renders a prefix: the GlanceBackend CRD requires `^https?://` on `spec.s3.host`,
and boto3 needs the scheme in `endpoint_url` for a non-AWS endpoint such as
Garage. Unpatched, every API request that touches an S3 image logs
"S3 URL mismatch for image ..., updating URL" and rewrites the location row,
and a genuine credential rotation cannot be told apart from the permanent false
positive. The patch strips the prefix the same way the store does. No upstream
test pins the old behaviour:
`S3CredentialUpdateTestCase` in `glance/tests/unit/common/test_utils.py` gives
every mocked store the bare host `s3.amazonaws.com`, and the single-store S3
tests in `glance/tests/unit/test_store_image.py` never reach
`_construct_s3_url`. The patch therefore carries no test hunk. Upstream
status: not yet proposed.

Glance 33.0.0 (2026.2) carries no twin of that patch, because it removed `_construct_s3_url`
together with the comparison it fed. Its `_update_s3_location_credentials`
runs on every image read and strips the credentials a legacy location URL
embeds, rewriting the location to the credential-free form the S3 driver of
glance_store 5.7.0 writes. The rewrite is lazy: a location no 2026.2 pod reads
keeps its embedded credentials. During a 2026.1 → 2026.2 rolling update the
patched 2026.1 pods, whose glance_store 5.4.0 reads the credentials from the
URL, put them back on each read and log "S3 URL mismatch", so a location can
flip back and forth until the last 2026.1 pod is gone.

**Source patch:**
`patches/glance/2026.2/0001-test-new-image-with-location-do-not-rely-on-dns-resolution.patch`
carries upstream commit `a37c43135e` (master, 2026-09-28), cherry-picked to
stable/2026.2 as `a3e5f490b7` (2026-09-30), until a glance tag contains it;
33.0.0 is the newest 33.x tag as of 2026-10-10. The test
`TestImageFactory.test_new_image_with_location` in
`glance/tests/unit/test_store_image.py` builds an image whose location is
`http://storeurl.com/container/<uuid>`. Glance 33.0.0 added an SSRF filter for
HTTP(S) locations: `_check_location_uri` (`glance/location.py`) calls
`store_utils.validate_external_location`, which hands `http` and `https`
locations to `validate_uri` (`glance/common/utils.py`), and
`get_validated_address` resolves the host with `socket.getaddrinfo`. The
domain `storeurl.com` answers NXDOMAIN since about 2026-10-09, the lookup
raises `socket.gaierror`, and the test fails with `BadStoreUri: Invalid
location` before any store backend runs. A suite that resolves a public host
cannot pass without DNS either. The patch mocks
`glance.common.utils.socket.getaddrinfo` for that one test and returns a
single fake address; the hunk is the upstream one verbatim, so the patch
reverse-applies on the first tag that contains the commit and is retired on
that Renovate bump. It changes a test module only, nothing in the built image,
so `verify_glance.sh` carries no assertion for it. There is no 2026.1 twin:
glance 32.0.0 has no `validate_uri`, so the test never resolves the host there.

`tests/container-images/verify_glance.sh` Test 12 drives the repair the built
image carries, under an `http://` and an `https://` host. On 2026.1 it calls
`_update_s3_location_and_store_id`: a location the driver's `StoreLocation` wrote has to stay unchanged while the credentials match, and
still has to be rewritten once the access key rotates. On 2026.2 it calls
`_update_s3_location_credentials`: a location the driver wrote carries no
credentials and stays unchanged, a legacy location with embedded credentials
becomes the driver-written URL, and a second pass changes nothing. An image
that carries neither function fails the test.

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (`gcc`, `cc`, `uv` and `python3-config` are not on `PATH`, and
  `/nix/store` holds no compiler, binutils or uv package)
- Virtualenv at `/var/lib/openstack` with all Glance dependencies and the S3 store driver
- `glance-manage` and `glance-api` CLIs available via `PATH`

**Unit tests:** glance ships a `.stestr.conf`, so `nix/lib/service-tests.nix`
runs its suite under stestr (the default path, as for keystone). No release
carries an exclude file. The first CI run of the 33.0.0 suite counted 2,423
tests with the one `test_new_image_with_location` failure the source patch
above removes; a run of the patched tree in the Docker build container
(local, arm64, 2026-10-10) counted 2,423 tests and passed with no failure:
2,422 passed, 1 skipped.

**Image contract check:** `tests/container-images/verify_glance.sh` is the hard
gate — it verifies the CLIs, importability, the uWSGI entry script, that uwsgi
imports `glance`, the S3 store driver's boto3 resolution, non-root execution, and the absence of build tools.
On 2026.1, its Test 12 fails against an image built without the
source patch above. Test 13 covers the RBD store's bindings with the checks
of `tests/lib/ceph_bindings.sh`, which the cinder and nova-compute scripts
share, with the `nix` origin: `ceph-bindings.pth` holds its single line,
`rados` and `rbd` import and resolve below the store path of
`nix/pkgs/ceph-bindings.nix`, and `/usr/lib/python3/dist-packages` is absent
from the virtualenv's `sys.path`. The store's guard attributes `rbd` and
`rados` must not be `None`, and `command -v ceph` and `command -v rbd` must
fail, so an `image.nix` edit that adds the ceph CLI to the glance image fails
the build.

**Build and verify:**

```bash
nix build .#glance-2026_1-image && ./result | docker load
bash tests/container-images/verify_glance.sh glance:2026.1
```

### placement

**Location:** `images/placement/image.nix`, built from the lock
`nix/locks/<release>/placement/` of the project `openstack-placement`

The image's one service-specific part is the WSGI entry script: upstream ships
no usable one for either release. 15.0.0 (2026.1) packages with
`pyproject.toml` and declares no WSGI script at all. 16.0.0 (2026.2) declares
only `placement-manage` and `placement-status` under `[project.scripts]` and
no WSGI script either. `image.nix` therefore writes
`/var/lib/openstack/bin/placement-api`, a two-line entry that calls
`placement.wsgi.init_application()`, under the upstream name for every
release.

The image stays config-free: placement locates its configuration via the
`OS_PLACEMENT_CONFIG_DIR` environment variable set by the operator.

**Runtime packages:** none beyond the venv.

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (`gcc`, `cc`, `uv` and `python3-config` are not on `PATH`, and
  `/nix/store` holds no compiler, binutils or uv package)
- Virtualenv at `/var/lib/openstack` with all Placement dependencies
- `placement-manage` and `placement-status` CLIs available via `PATH`
- The uWSGI entry script at `/var/lib/openstack/bin/placement-api`

**Image contract check:** `tests/container-images/verify_placement.sh` is the
hard gate — it verifies the CLIs, importability, the uWSGI entry script
(present, executable, parsable, and its import target resolvable), that uwsgi
runs and imports `placement`, non-root execution, and the absence of build tools.

**Build and verify:**

```bash
nix build .#placement-2026_1-image && ./result | docker load
bash tests/container-images/verify_placement.sh placement:2026.1
```

### barbican

**Location:** `images/barbican/image.nix`, built from the lock
`nix/locks/<release>/barbican/`

The image ships no WSGI entry script at all. Both releases ship
`barbican/wsgi/api.py` with a module-level `application`, so the
barbican-operator launches uWSGI with the stock module path
`barbican.wsgi.api:application` against config mounted at `/etc/barbican/`.
Placement's entry script is written by hand because upstream ships no usable
one, and glance carries the `glance-wsgi-api` shim because its stock module
path ignores the operator's config layout. Barbican needs neither.

The image stays config-free: the barbican-operator mounts `barbican.conf` and
`barbican-api-paste.ini` under `/etc/barbican/`.

**Runtime packages:** none beyond the venv.

**Source patch:**
`patches/barbican/2026.1/0001-add-batched-db-cleanup-to-prevent-innodb-buffer-pool-exhaustion.patch`
carries upstream commit `a28ddb94c3` (master, 2026-06-03, Closes-Bug
#2155108) to Barbican 22.0.0. Barbican 23.0.0 contains it, no 22.0.x tag
exists, and stable/2026.1 does not carry it. Barbican 22.0.0 runs the whole of
`barbican-manage db clean` in one transaction: `clean_command`
(`barbican/model/clean.py`) commits once, after the last table. The statements
filter on `deleted`, `deleted_at` and `expiration`, which no index covers, so
each one reads its whole table and locks what it reads. The pass that
soft-deletes expired secrets selects the matching rows first and updates them
afterwards. A secret the API commits between the two fails the update with
MariaDB error 1020 ("Record has changed since last read"), and the rollback
discards the whole run. Against MariaDB 12.3.3 under concurrent API writes the
published 2026.1 image failed 13 of 13 runs this way, and in the playground
cluster all seven attempts of the clean-up Job of 2026-11-12 failed. The
upstream commit selects up to 10,000 ids per batch, changes those rows by
primary key and commits each batch, so a failed run keeps what it committed.
The cherry-pick applies without a conflict, and `clean.py`, `db_manage.py` and
`test_db_cleanup.py` then equal their 23.0.0 versions; the upstream test hunks
travel inside the patch. The legacy `barbican-db-manage` entry point gains a
`--batch-size` option. At this point of the series
`barbican-manage db clean`, the command the barbican-operator runs, takes
none and uses 10,000; the batch-size patch below lowers the default to 500
and adds the options. The retry assertion of
`verify_barbican.sh` covers the backport as well, because without it no batch
commits on its own. No 2026.2 twin: 23.0.0 carries the commit. Upstream
status: merged on master as `a28ddb94c3` (2026-06-03).

**Source patch:**
`patches/barbican/2026.1/0002-retry-a-clean-up-batch-that-conflicts-with-a-concurrent-write.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0001-retry-a-clean-up-batch-that-conflicts-with-a-concurrent-write.patch`
retry a clean-up batch that loses against a concurrent write. The twins differ
in their `Applies to` line only. The batched code of 23.0.0 retries no batch.
Its `_soft_delete_expired_secrets` is still one `UPDATE` that reads all of
`secrets` and holds its locks until the next batch commits. A loop that finds
no id leaves its transaction open, so the next table is read from an old
snapshot, and a row written since then fails the batch with 1020. Under
concurrent API writes the published 2026.2 image failed 4 of 6 local runs with
30,000 soft-deleted secrets in the retention window and 1 of 8 with
`--min-days 0`, with 1020 on `secrets`, `secret_user_metadata` or `orders`.
oslo.db raises `DBDeadlock` for MySQL errors 1213 and 1205 and its subclass
`DBConsistencyError` for 1020, and upstream catches neither. The patch moves
the six loops of `barbican/model/clean.py` onto two helpers and batches
`_soft_delete_expired_secrets` the same way. `_run_batch`, wrapped in
`oslo_db.api.wrap_db_retry`, rolls back a batch that raised `DBDeadlock`, logs
a WARNING that names the table, and runs the batch again, up to ten times. The
waits add up to 75 seconds at most, against the one-hour
`activeDeadlineSeconds` of the clean-up Job. Every other exception passes
through on its first occurrence. When the retries run out,
`barbican-manage db clean` exits non-zero, the Job retries the pod, and the
next attempt continues behind the committed batches.

At this point of the series a batch still commits 10,000 rows (the batch-size
patch below lowers that to 500), but each `DELETE` or `UPDATE` names at most
500 of its ids. MariaDB 12.3.3 runs a `DELETE` that names 10,000 ids of a
50,000-row table as a full table scan. Under REPEATABLE READ that scan fails
with 1020 on any row written after the batch read its ids, and every retry
meets the same race: in the reproduction of issue #1705, the retry without the
split failed 4 of 5 runs after ten retries of one batch. With 500 ids the
statement reads only the rows of its batch through the primary key, and the
patched images passed five runs in a row. No upstream test moves. The patch
adds eight tests to `barbican/tests/cmd/test_db_cleanup.py`: retries after
`DBDeadlock` and `DBConsistencyError`, committed batches kept across a retry,
the error after the last retry, the expired-secrets pass in batches, no commit
when nothing expired, one batch split over several statements, and a batch
rolled back and run again after a conflict on its second statement.
`verify_barbican.sh` makes the first commit of a clean-up raise `DBDeadlock`
in the built image and expects the row to be deleted in the second. Upstream
status: not yet proposed.

**Source patch:**
`patches/barbican/2026.1/0003-carry-the-openbao-storage-index-from-a-write-to-its-reads.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0002-carry-the-openbao-storage-index-from-a-write-to-its-reads.patch`
let a secret read back right after its write on a multi-replica OpenBao. The
twins carry the same code and tests and differ in their `Applies to` line and
in the context of the `vault_secret_store.py` hunks. Upstream, castellan's
`VaultKeyManager` sends every request with the token header only, and OpenBao
answers reads on its standby nodes. A standby that has not applied the write
yet answers 404, castellan raises `ManagedObjectNotFoundError`, and Barbican
answers HTTP 500. On a ControlPlane with three Barbican API replicas and a
three-replica OpenBao 2.6.3, 3.3 % of the payload downloads of one day failed
this way, each for a secret stored milliseconds earlier (issue #1703). OpenBao
2.7 answers a write with an `X-Vault-Index` storage index, and a standby that
receives the index with `X-Vault-Inconsistent: forward-active-node` forwards
the request to the active node until it has applied the index itself.

The patch mounts a requests adapter on castellan's session. The adapter
records the index of each write, `VaultSecretStore` stores it in the
`vault_index` row of `secret_store_metadata` next to `key_id`, and every read
of that secret sends it with both headers. The first request after an AppRole
login carries the login's index instead, because OpenBao takes one index and
the login's is the later one. The plugin stores no index longer than the
255-character column, and none that is not printable ASCII without
whitespace; it logs a WARNING for each. A key manager without a requests
session turns the tracking off, with one WARNING. Against a server that
returns no index (OpenBao before 2.7, HashiCorp Vault Community) the plugin
writes no row and sends no header, and a secret stored before the patch is
read from whichever node answers. An image without the patch ignores the row.
No upstream test moves. The patch adds
`barbican/tests/plugin/test_vault_secret_store.py`, twenty-one tests that mock
the transport below the adapter. `verify_barbican.sh` drives the adapter
through a write and a read in the built image and fails on the import without
the patch, and `tests/e2e/c5c3/full-controlplane-keystone` finds the
`vault_index` row in the database of a ControlPlane. Upstream status: not yet
proposed.

**Source patch:**
`patches/barbican/2026.1/0004-retry-secret-metadata-writes-that-conflict-with-a-concurrent-write.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0003-retry-secret-metadata-writes-that-conflict-with-a-concurrent-write.patch`
retry a write to the user metadata of a secret that loses against a concurrent
request. The twins differ in their `Applies to` line only. Three methods of
`SecretUserMetadatumRepo` write the metadata: `create_replace_user_metadata`
for `PUT /v1/secrets/{id}/metadata`, `create_replace_user_metadatum` for
`POST /v1/secrets/{id}/metadata` and `PUT /v1/secrets/{id}/metadata/{key}`,
and `delete_metadatum` for `DELETE /v1/secrets/{id}/metadata/{key}`. Each one
deletes rows of `secret_user_metadata` and inserts the new ones in the
transaction of the request, which `BarbicanTransactionHook` commits after the
controller returns. Two requests for different new secrets can deadlock on a
gap of the unique index `_secret_key_uc` (MySQL error 1213). In the playground
cluster 2 of 197,531 metadata PUTs answered 500 this way. Two writes to the
metadata of one secret fail with MariaDB error 1020 under
`innodb_snapshot_isolation=ON`: in a local rig with eight concurrent writers,
109 to 140 of 160 such calls failed on the published images. oslo.db raises
`DBDeadlock` for 1213 and its subclass `DBConsistencyError` for 1020. Nothing
retries either error, and `handle_exceptions` answers 500.

The patch adds `retry_on_write_conflict` to `barbican/model/repositories.py`
and decorates the three methods with it. On `DBDeadlock` the decorator rolls
the session back, logs a WARNING with the method and the error class, and
runs the method again in a new transaction through `oslo_db.api.wrap_db_retry`.
The WARNING leaves out the exception text, because that text carries the SQL
statement with the metadata values. The first wait is 0.05 seconds and the
bound of each later wait doubles up to 1 second, so ten retries wait 6.55
seconds at most. When the retries run out, oslo.db logs "DB exceeded retry
limit." and the request answers 500 as before, with nothing of it stored. The
deadlock still happens and `Innodb_deadlocks` still counts it; the patch runs
the write again. In the rig no call failed with the patch, at 8 and at 32
threads. The patch needs no operator configuration. No upstream test moves.
The patch adds fifteen tests to
`barbican/tests/model/repositories/test_repositories_secret_metadata.py`:
retries after `DBDeadlock` and `DBConsistencyError` on the INSERT and on the
DELETE, a concurrent request that commits first, the error after the last
retry, and no retry of a lost connection, a duplicate entry or a missing
reference. Four tests in `barbican/tests/api/controllers/test_secretmeta.py`,
one per endpoint, send a request whose write fails once. Each checks the
response, the stored metadata, and that the request wrote nothing before the
repository method, because the rollback of the retry would discard such a
write. `verify_barbican.sh` Test 11 makes
the first INSERT or DELETE of each method raise `DBDeadlock` in the built
image and expects the metadata to be stored. Upstream status: not yet
proposed.

**Source patch:**
`patches/barbican/2026.1/0005-do-not-send-a-json-body-with-204-responses.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0004-do-not-send-a-json-body-with-204-responses.patch`
make five requests answer 204 without a body. The twins differ in their
`Applies to` line only. The requests are
`DELETE /v1/secrets/{id}/metadata/{key}`, `PUT` and
`DELETE /v1/project-quotas/{project}`, and `POST` and
`DELETE /v1/secret-stores/{id}/preferred`. Upstream exposes their handlers
with `template='json'`, and each handler returns nothing. pecan renders the
`None` as `null`, clears the content type for the 204 and keeps the 4-byte
body. uWSGI sends it, and Envoy resets the upstream stream with
`protocol_error` and answers the client 502, although Barbican has committed
the write. In the playground cluster all 6 metadatum DELETEs from 2026-11-17
14:17 to 2026-11-18 07:55 UTC were answered 502, and
`SecretMetadataTest.test_secret_metadata` was the only failing Tempest test
(issue #1811). The Tempest jobs of this repository reach Barbican without a
proxy and do not see the fault.

The patch is a backport of the open upstream review 1010872 (patch set 1,
commit `b7c268371b`), which no tag contains. It drops the template from the
five handlers and puts `@utils.allow_all_content_types` on the four that
lacked it, the form `SecretController.on_delete` has. The template cannot go
alone: the accepted content types come from it, and without one pecan answers
406 to `Accept: application/json`, which Tempest and python-barbicanclient
send. With only the template removed from the metadatum DELETE, the 2026.1
image answered 406 to `application/json` and to `text/plain`. On the four
handlers that lacked the decorator, a request that accepts only a non-JSON
type, such as `text/plain`, got 406 before the patch and now gets the
handler's answer. Error answers stay JSON, because `pecan.abort` builds them
from the `Accept` header. The patch needs no operator configuration. The
upstream test hunks travel inside the patch: `test_can_delete_secret_metadatum`,
`test_should_put_project_quotas`, `test_should_delete_specific_project_quotas`,
the helper `create_a_project_quotas`,
`test_set_a_preferred_secret_store_when_no_error` and
`test_unset_a_preferred_secret_store_when_no_error` assert an empty body, and
8 of the 52 tests of the three modules fail without the code change. The
upstream release note travels with them; the image does not install it.
`verify_barbican.sh` Test 12 sends the five requests with
`Accept: application/json` to the WSGI application of the built image and
expects 204 with an empty body. It then sends the quota PUT without a body,
the quota DELETE and the preferred-store DELETE with nothing left to delete,
and expects 400, 404 and 404, each with a JSON object as the body. Upstream
status: proposed as
[openstack/barbican change 1010872](https://review.opendev.org/c/openstack/barbican/+/1010872).

**Source patch:**
`patches/barbican/2026.1/0006-commit-the-clean-up-in-small-batches-with-an-optional-pause.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0005-commit-the-clean-up-in-small-batches-with-an-optional-pause.patch`
make `barbican-manage db clean` commit 500 rows per transaction and give it
the options `--batch-size` and `--batch-pause-ms`. The twins differ in their
`Applies to` line only. Before this patch a batch commits 10,000 rows, and
the command has no option to change that. On a Galera cluster one commit is
one write set, which the other members apply with their applier thread
before any later commit. The MariaDB of a ControlPlane runs one applier
thread, because mariadb-operator defaults `replicaThreads` to 1. While the
two other members apply a 10,000-row write set, their receive queues pass the
flow control limit, and the cluster pauses the commits of every database. In
the playground cluster one clean-up run paused the cluster for 20 to 65 % of
every minute, and during eight runs on 2026-11-18 the public gateway answered
73 requests with 5xx, among them Keystone 503 after a commit waited 10 s
(issue #1830). On a three-member rig with one applier thread, 500 rows per
commit cut the longest commit of another database during a run from
17,487 ms to 2,766 ms and the time under flow control from 313 s to 156 s.
With 100-row batches or pauses of 100 to 500 ms the cluster still spent 112 to
178 s under flow control, the longest commit stayed between 2.0 and 8.9 s,
and the run took up to 2.8 times as long.

The patch sets `DEFAULT_CLEANUP_BATCH_SIZE` to 500, so a default batch is
one statement of `_IDS_PER_STATEMENT` ids, and adds
`DEFAULT_CLEANUP_BATCH_PAUSE_MS = 0`. `_run_batches` waits the pause after
each committed batch, once for a batch that `wrap_db_retry` runs again, and
never after the empty query that ends a loop. No index covers the filters of
the id queries, so each id query walked the primary key from the first row
and read again the rows the batches before it had passed, 20 times as often
with 500-row batches as with 10,000. `_run_batch` therefore reads the ids in
id order and only those after the last id of the batch before. MariaDB reads
the three-table join of the ACL-user id query from `secret_acls` and sorts all
of it for every batch, so the patch starts that query with
`SELECT STRAIGHT_JOIN` on MySQL and MariaDB, and `secret_acl_users` is read
from the last id on. On one
MariaDB 12.3.3 node with 250,000 secrets and 1.75 million metadata rows, a run
that changes 460,000 rows read 367.5 million rows in 241.0 s with 500-row
batches without the id order, 4.2 million in 37.6 to 71.2 s over four runs
with it, and 24.3 million in 56.3 s with 10,000-row batches without it.
`clean_command` takes
`batch_pause_ms`, holds the pause in a module-level value for the length of
its run, and rejects a `batch_size` below 1 and a negative `batch_pause_ms`
with a `ValueError` before it touches the database. It logs both values once
at INFO, `Clean-up batches: 500 rows per commit, 0 ms pause after each
commit`. `barbican-manage db clean` gains `--batch-size` (`-b`, default 500)
and `--batch-pause-ms` (default 0), and answers a rejected value with
`ERROR: batch_size must be at least 1, got 0` and exit code 1. The legacy
`barbican-db-manage` takes the new batch default through the same constant
and has no pause option. The barbican-operator passes the two flags only when
`spec.dbClean.batchSize` or `spec.dbClean.batchPauseMilliseconds` is set,
because an image without the patch answers them with `unrecognized
arguments` and exit code 2. The upstream tests `test_db_clean_no_args` and
`test_db_clean_with_args` pin the keyword arguments of `clean_command` and
move with the patch, and so does the retry patch's
`test_run_batch_names_a_bounded_number_of_ids_per_statement`, because
`_run_batch` returns the last id it read with the count. The patch adds
`test_db_clean_with_batch_args` and nine tests of `clean_command` to
`barbican/tests/cmd/test_db_cleanup.py`, covering the pauses, the defaults and
their INFO line, the reset after a run, a retried batch, the last retry and
the two rejected values, a test that each batch reads on after the last id
of the batch before, and one that the id query of the ACL users starts with
`SELECT STRAIGHT_JOIN` on MySQL and MariaDB.
`verify_barbican.sh` Test 13 checks the defaults and the `--help` text of both
options, cleans five rows in batches of 2 with a 7 ms pause in the built
image and expects three pauses, and expects exit code 1 and the error line
from `--batch-size 0`. Upstream status: not yet proposed.

**Source patch:**
`patches/barbican/2026.1/0007-clear-the-request-session-when-its-commit-fails.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0006-clear-the-request-session-when-its-commit-fails.patch`
clear the database session of a request whose commit or rollback raises. The
twins differ in their `Applies to` line only. `BarbicanTransactionHook`
(`barbican/api/hooks.py`) hands `repositories.commit`, `rollback` and
`clear` to pecan's `TransactionHook`, whose `after()` (pecan 1.7.0 and
1.8.0) commits or rolls back and only then clears. When the commit raises,
for example on the 10 s socket read timeout while the Galera cluster is
paused, the clear never runs. SQLAlchemy leaves the session of the worker
thread in `prepared` state, the thread's next request gets the same session,
and its first statement fails with `InvalidRequestError`, so one stalled
commit fails two requests or more (issue #1830). The patch runs pecan's
`after()` in a `try` and `repositories.clear()` in its `finally`. The
exception of the commit propagates as before, and the failing request still
answers 500. On the success path the second clear finds no session and does
nothing. The patch needs no operator configuration. No upstream test covers
the hook; the patch adds `barbican/tests/api/test_hooks.py`. Four unit tests
drive `after()` with a raising commit, a raising rollback, a request that is
not transactional and a successful commit. A request test makes the commit
of `POST /secrets/` fail through a listener on the engine and expects the
following `GET /secrets/`, which answers 500 without the patch, to answer
200. `verify_barbican.sh` Test 14 runs the hook of the built image with a
commit that raises `DBConnectionError` and expects a new session that runs
`SELECT 1`. Upstream status: not yet proposed.

**Source patch:**
`patches/barbican/2026.1/0008-delete-soft-deleted-dependents-with-their-parent-in-the-clean-up.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0007-delete-soft-deleted-dependents-with-their-parent-in-the-clean-up.patch`
make the three parent passes of the clean-up delete the soft-deleted rows that
still reference the parents of a batch. The twins differ in their `Applies to`
line only. Barbican soft-deletes a parent row first and each of its child rows
afterwards, and every row takes a `utcnow()` of its own. `deleted_at` holds
whole seconds, so a delete that crosses a second boundary writes second S on
the parent and S+1 on a child. The clean-up computes one cutoff per run and
compares each table with it on its own. With the cutoff between the two
values, the pass over the child table keeps the row, and the `DELETE` of the
parent fails on the foreign key with MariaDB error 1451. In the playground the
hourly clean-up failed nine times this way between 2026-11-19 and 2026-11-23
(issue #1861). A retry of the batch reads the same rows, because the cutoff
stays the same for the whole run. `cleanup_parent_with_no_child` gains
`dependent_keys`, and the secret, order and container passes name the nine
foreign keys whose rows Barbican soft-deletes apart from their parent. Before
a batch deletes its parents, it reads the soft-deleted rows that reference
them, whatever their `deleted_at`, and deletes them by id in the same
transaction, at most 500 ids per statement. Each such batch logs
`Clean-up batch for Secret/no-Order deletes 1 soft-deleted SecretStoreMetadatum entries ahead of their own cutoff, with the parents they reference`
at INFO, and the INFO line of the pass ends with
`, their soft-deleted dependents included`. With this patch alone, a child row
that was never soft-deleted still fails the run with 1451. The clean-up patch
0010 (2026.2: 0009) below deletes such a row and ends the line with
`, their dependents included`. The patch also corrects the count
of a failed run. Upstream `clean_command` sums the counts of the passes that
returned, so the batches of the failing pass are missing, and a run that had
deleted rows logs `0 entries were committed before the failure.` The patch
adds the rows of each committed batch to a module-level count, which
`clean_command` resets when a run starts and reports when it fails. This patch
moves no upstream test: `test_db_cleanup_raise_integrity_error` still expects
`DBReferenceError` for a child row that was never soft-deleted, until 0010
(2026.2: 0009) blocks the secret with a `SecretACL` row instead. The patch adds
twelve tests to `barbican/tests/cmd/test_db_cleanup.py`, and ten of them fail
without the change to `clean.py`. Upstream status: not yet proposed.
`verify_barbican.sh` Test 15 cleans a secret whose two metadata rows carry a
`deleted_at` 1 s after its own, and expects a failed run in the built image to
report the 4 rows its batches committed.

**Source patch:**
`patches/barbican/2026.1/0009-lock-the-secret-before-a-request-writes-below-it.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0008-lock-the-secret-before-a-request-writes-below-it.patch`
lock the row of a secret before a request writes below that secret or deletes
it. The changed lines of the twins are the same. Their `Applies to` lines, some
blob ids and some hunk positions differ, because 23.0.0 changes `secrets.py`,
`exception.py` and `test_secrets.py`.

Without the lock, a write and the `DELETE` of the same secret both read the
secret first. The write commits its row, and the delete reads the child rows in
an older snapshot. The row stays with `deleted = 0` below a secret with
`deleted = 1`. The client got 201 or 200 for data that is gone with the secret,
and `barbican-manage db clean` fails on the row with MariaDB error 1451 in
every run. One such row stopped the hourly clean-up of the playground for more
than 18 hours (issue #1914). A probe sent 200 overlapping pairs of a write and a
`DELETE` through the WSGI application to one MariaDB 12.3.4 node on 2026-11-30.
It counted the rows with `deleted = 0` below deleted secrets, and the writes
answered 404 by the patched image:

| Write | Rows, unpatched 2026.1 image | Rows, patched | Writes answered 404, patched |
|---|---|---|---|
| `PUT /v1/secrets/{id}/metadata` | 91 | 0 | 34 |
| `POST /v1/secrets/{id}/metadata` | 120 | 0 | 34 |
| `POST /v1/secrets/{id}/consumers` | 195 | 0 | 39 |
| `PUT /v1/secrets/{id}/acl` | 147 | 0 | 35 |
| `POST /v1/secrets/{id}/consumers`, for a consumer deleted before | 197 | 0 | 186 |

All 1,000 deletes of the patched image answered 204, and no request answered
500.

`SecretsController._lookup` calls the new `SecretRepo.lock_secret_by_id`, a
`SELECT ... FOR UPDATE` of the secret id, before it loads the secret. The lock
covers eleven requests: the payload `PUT` and the `DELETE` of
`/v1/secrets/{id}`, `PUT` and `POST` of `/metadata`, `PUT` and `DELETE` of
`/metadata/{key}`, `POST` and `DELETE` of `/consumers`, and `PUT`, `PATCH` and
`DELETE` of `/acl`. A write that overlaps the delete either commits before the
delete reads the child rows, or answers 404 `Secret not found.` `GET` and
`HEAD` requests take no lock and do not wait. The lock has to be the first
statement of its transaction. A transaction that has read before keeps its
older snapshot, and a late lock can fail with MariaDB error 1020.

`_lookup` reads the whole body of the request before it takes the lock. Pecan
reads a JSON body between `_lookup` and the policy check, and the payload `PUT`
reads its body after the check. Without the early read, a client that sends its
body slowly would hold the lock for that time, even if the policy rejects the
request. With the uWSGI command of the operator and `read_timeout=10`, one
client sent its body over 20 s, one byte per second, and another client wrote
metadata to the same secret. The second client received 201 after at most
0.07 s. Without the early read it received an empty reply after 70 s. WebOb
copies a body of more than 10 KiB to a temporary file, and the API pods of the
operator have no writable temporary directory. Such a write therefore fails
there. It answers 500 and takes no lock. On an unpatched image a payload `PUT`
of that size answers 500 as well, and a metadata `PUT` gets an empty reply
after 60 s.

A rollback releases the lock. Where a request goes on after one and can still
insert rows, `SecretRepo.lock_secret_again` takes the lock before the next read,
and the request answers 404 when the secret is gone. This happens in each
attempt of the two metadata methods that insert rows, after the failed insert
of a consumer that exists already, and after the failed insert of a project
that another request inserted first (`POST /consumers` and the payload `PUT`).
A retried `DELETE /metadata/{key}` runs without the lock, because it inserts
nothing. With the default policy, only a `POST /consumers` that a read ACL
allows for another project can lose the insert of its project.

A wait for the row lock ends after the shorter of the `read_timeout` of the
connection and `innodb_lock_wait_timeout` (50 s by default). The operator sets
`read_timeout=10` unless `connection_parameters` is set, see
[Database socket timeouts](../../guides/advanced-configuration.md#database-socket-timeouts).
A `DBConnectionError` from the socket timeout is not retried. No request below
stores anything when its lock fails:

| Lock | `innodb_lock_wait_timeout` is shorter, or there is no socket timeout | Operator default |
|---|---|---|
| First lock | One wait, then error 1205 and a 500. | One wait of about 10 s, then `DBConnectionError` and a 500. |
| After a duplicate consumer or a lost project insert | One wait per lock, then error 1205 and a 500. If the earlier waits succeed, a payload `PUT` can wait twice and a `POST /consumers` three times. | One wait of about 10 s, then `DBConnectionError` and a 500. |
| In the metadata writes | Error 1205 is retried. After a conflict, the waits and pauses add up to ten times the lock wait timeout plus 6.55 s (506.55 s at 50 s), then a 500. | The first wait that reaches about 10 s ends the request with `DBConnectionError` and a 500. Shorter waits can still add up over the retries. |

`_lookup` is part of the routing, outside the error handling of the request
methods. When an error leaves it, uWSGI logs the request with status 500 but
sends no response. On an unpatched image whose lookup failed with error 1205,
the client received an empty reply after 63 s, with a lock wait timeout of 3 s
and the uWSGI command of the operator. The patch handles an error of the early
read and of the first lock with the `handle_exceptions` decorator of the request
methods. It logs the error, and the client received the 500 after 3.05 s. An
error of the query that loads the secret after the lock still sends no response.

`_lookup` runs before the policy check. A request that the policy rejects
therefore holds the lock until its 403 rolls the transaction back, but not while
its client sends the body. The payload `PUT` and the `DELETE` call the secret
store while they hold the lock. Each writing request costs one locking read by
primary key, plus one for each time it takes the lock again.

The lock does not cover `POST /v1/containers`,
`POST /v1/containers/{id}/secrets`, and the consumers and ACLs of containers.
The expired-secret pass and the Keystone listener also soft-delete secrets
without it. A row lock is local to one Galera member, and Galera does not
certify the insert of a child row against an update of its parent. With the
write on one member and the delete on another, 100 runs with a prototype of the
patch on 2026-11-30 gave these results. A failed delete answered 500, or its
commit failed with error 1213:

| Write | Rows with `deleted = 0`, without the lock | With the lock | Failed deletes, without the lock | With the lock |
|---|---|---|---|---|
| `PUT /v1/secrets/{id}/metadata` | 62 | 1 | 7 | 78 |
| `POST /v1/secrets/{id}/consumers` | 55 | 9 | 22 | 67 |

The lock closes the race when one member takes all writes. That is the case in
CobaltCore OpenStack, because MaxScale
[sends every statement to the Galera primary](../infrastructure/infrastructure-manifests.md#mariadb-galera-cluster).
With several writers the lock makes the race rarer, and more deletes fail.

No upstream test moves. The patch adds 73 tests, with
`barbican/tests/common/test_resources.py` as a new file. SQLite renders no
`FOR UPDATE`, so they check the order of the body read, the calls and the
statements, the 404 and 500 responses and the stored rows, and that the query
compiled for MySQL ends with `FOR UPDATE`. `verify_barbican.sh` Test 16 sends
requests through the WSGI application of the built image. It checks that writing
requests lock first and that `GET` requests do not, that a JSON body is read
before the lock, the 500 of a failed first lock, the 404 of the metadata writes,
the consumer that is registered again, and both requests after a lost project
insert. Upstream status: not yet proposed.

**Source patch:**
`patches/barbican/2026.1/0010-delete-live-dependents-with-their-soft-deleted-parent-in-the-clean-up.patch`
and its 2026.2 twin
`patches/barbican/2026.2/0009-delete-live-dependents-with-their-soft-deleted-parent-in-the-clean-up.patch`
make the clean-up delete rows that were never soft-deleted together with their
soft-deleted parent, and name the parents that a failed run could not delete.
The twins differ in their `Applies to` line only.

A row with `deleted = 0` below a soft-deleted parent fails the run with MariaDB
error 1451 every time once the parent is past the cutoff. In the playground one
such row made 114 of 114 attempts fail (issue #1914). The passes after the
`Secret` pass never ran, and the ControlPlane was not Ready. Upstream leaves
such a row when a write overlaps the delete of its secret, which the lock patch
above prevents on one writer. A second Galera writer, a container request and
the expired-secret pass (for the consumers of a secret) can still leave one,
and a database can hold rows from before the lock patch. Issue #1861 had
decided that such a row keeps failing the run. The author revised that decision
on 2026-11-30.

`_delete_dependents` replaces `_delete_soft_deleted_dependents`. It deletes
rows that reference the parents of a pass through one of the
[nine keys](../barbican/barbican-crd.md#dbcleanspec) in `dependent_keys`,
whether they were soft-deleted or not, at most 500 ids per statement. The
returned count and the count of a failed run include these rows. Parents are
selected as before. A row stays while every parent it references through these
keys is live or still inside its retention. A `container_secret` row references
both a container and a secret and is deleted with either one. A live container
can therefore lose its reference to a purged secret, and
`GET /v1/containers/{id}` no longer returns that reference.

Nothing limits the rows below one parent that were never soft-deleted. The
`DELETE` of a secret soft-deletes at most ten of its consumers
(`default_limit_paging`), the expired-secret pass none, and `quota_consumers` is
unlimited by default. In the transaction of their parents they would be one
Galera write set that `--batch-size` does not bound. Each pass therefore deletes
them before its first parent, at most `--batch-size` rows per commit, with the
pause after each commit. It skips the rows of a parent that a table outside the
keys still references, because the delete of that parent fails. Rows that appear
later, and soft-deleted rows with a later `deleted_at` than their parent, still
go in the transaction of the parent. So do the rows of `secret_store_metadata`:
Barbican writes only a few of them per payload, and a `key_id` row must not be
deleted before its secret. The query joins each row to its parent by primary
key. Without a hint MariaDB read such a join from `secrets` and sorted the
result for every batch, so the query uses `SELECT STRAIGHT_JOIN`, as the ACL
pass does. With it, `EXPLAIN` shows that the query of each of the other eight
keys reads its table in primary key order and does not sort.

The pass over the parents still selects a blocked parent, because its delete has
to fail the run. A batch first reads which of its parents a table outside the
keys references, and deletes those before any other row. It does so for all of
its parents, at most 500 ids per statement, through the new `before_fn` of
`_run_batches`. That `DELETE` fails before the batch deletes another row or logs
that it does, also with a `--batch-size` above 500. In the other order, a
blocked parent could have any number of rows deleted in one transaction and
rolled back.

The INFO line for soft-deleted rows counts only those. For the other rows, each
batch logs at WARNING, for example
`Clean-up batch for Secret/no-Order deletes 1 SecretUserMetadatum entries that were never soft-deleted, with the soft-deleted parents they reference: <id>`.
The line names the first ten parent ids in order and counts the rest, as in
` and 2 more`. The INFO line of the pass ends with
`, their dependents included`.

The `key_id` row of `secret_store_metadata` is the only reference to a payload
in OpenBao. The `DELETE` of a secret soft-deletes the `key_id` rows whose
payloads it removes, so a `key_id` row that was never soft-deleted can belong
to a payload that is still there. The clean-up does not delete payloads. It
deletes such a row in the transaction of its secret, so a failed batch keeps
both. Before that, `_log_live_key_ids` logs a WARNING with the `key_id` and the
secret, for every such row. After the commit this line is the only reference to
the payload, and the log of a run that fails later can be lost.

A blocked secret fails the run after the batches before it have committed.
Before its first batch of secrets, the pass checks with one join whether a table
outside the keys references a secret that it selects. If one does, each batch
leaves out the secrets with a `key_id` row that was never soft-deleted. It reads
them through the index on `secret_id`. The run still fails on the blocked
secret, and the first run that finds no blocked secret deletes the secrets that
were left out. A blocking row that is committed after the check, and a
`container_acls` row that fails the later pass over containers, are not covered.
[DBCleanSpec](../barbican/barbican-crd.md#dbcleanspec) describes the line, how
to keep it, and how to find and delete the payload.

A row in a table outside the nine keys still fails the run: `secret_acls` when
the run has no `--soft-delete-expired-secrets`, and `container_acls`. Before
the failed batch rolls back, the new `_log_blocking_references` reads the
foreign keys into the parent table, except the keys in `dependent_keys`. For
each one that still references the parents of the failed `DELETE`, it logs an
ERROR such as
`Clean-up batch for Secret/no-Order cannot delete 1 Secret entries that secret_acls.secret_id still references: <id>`.
oslo.log appends the `DBReferenceError` to the line. If this read fails, a
WARNING says so and the `DBReferenceError` still ends the run. The read uses
the snapshot of the batch, so it does not name a blocking row that was
committed after that snapshot started.

On 2026-11-30 the patched 2026.1 image cleaned a MariaDB 12.3.4 database with
leftovers of the unpatched image. With
`db clean --min-days 0 --soft-delete-expired-secrets` it exited 0 and deleted
993 soft-deleted secrets with 216 `secret_user_metadata` and 387
`secret_consumer_metadata` rows that were never soft-deleted. On the same
database, the unpatched image exited 1 with error 1451. Without
`--soft-delete-expired-secrets`, the patched image deleted the same 603 rows,
then exited 1 on the `secret_acls` rows and logged one ERROR for the 80 secrets
they blocked in that batch. None of the secrets with a `secret_acls` row had
such rows.

The same image also cleaned 2,000 soft-deleted secrets, one of them with 20,000
consumers that were never soft-deleted, in a database with 200,000 live secrets
and 600,000 of their `secret_store_metadata` rows. With the default batch size
it deleted 22,000 rows in 44 transactions of 500 rows each, in 2.1 s in each of
two runs. With these consumers in the transaction of their secret, the clean-up
took 1.4 s, and its largest transaction had 20,500 rows.

In another database, two soft-deleted secrets each had a `key_id` row that was
never soft-deleted. One of them also had 20,000 such consumers and a
`secret_acls` row. The run deleted no row, logged only the ERROR and kept both
`key_id` rows. With the dependents deleted before the parents, and these
`key_id` rows before both, the failed run committed the delete of the `key_id`
row of the other secret. It also rolled back the 20,001 rows of the blocked
secret, after it had logged their delete, the `key_id` included.

Two more runs had a `secret_acls` row in a later part of the pass. Of 1,200
soft-deleted secrets, sorted by id, the 3rd had a `key_id` row that was never
soft-deleted and the 700th the `secret_acls` row. With the default batch size
the run deleted the other 499 secrets of its first batch, failed, and kept the
`key_id` row. Without the check, it committed the delete of that row. Of 10,000
soft-deleted secrets, each with a store metadata row that was never soft-deleted
and is not a `key_id`, the 9,800th had the `secret_acls` row. With a batch size
of 10,000 the run deleted no row and logged no WARNING. With the blocked
secrets looked up 500 at a time, between the deletes, it rolled back 19,000
rows and logged 19 WARNING lines.

Five tests in `barbican/tests/cmd/test_db_cleanup.py` move. The upstream
`test_db_cleanup_raise_integrity_error` and the test for the batch count of a
failed pass now use a `SecretACL` row to block the secret. The test for a
blocked batch also expects the ERROR line, no WARNING, and no `DELETE` but the
one of the secret. The test for bounded statements expects the WARNING, and the
test without dependents expects the new end of the INFO line. Seventeen tests
are new. They cover the nine keys, live parents and parents inside their
retention, the consumer of an expired secret, the ten ids of a log line, the
WARNING for each `key_id`, the `key_id` rows of a failed batch and of the
batches before it, the commit of a `key_id` row, the rows per commit, the rows
of a blocked parent, a blocked parent in the second statement of its batch, a
blocking row that is deleted meanwhile, a retried batch, and a failed read of
the blocking rows.
`verify_barbican.sh` Test 15 now blocks the failed run with a `SecretACL` row.
Test 17 cleans a soft-deleted secret with three rows that were never
soft-deleted in the built image. The batch size is 1, and the last of the three
commits deletes the `key_id` row with the secret. The rows of a live secret
stay. The test checks the WARNING lines, the one for the `key_id` included. Then
a `SecretACL` row blocks a secret, and another secret with a lower id has a
`key_id` row. With both in one batch, the test checks the ERROR line, that no
WARNING is logged and no other `DELETE` is sent. Then each secret has a batch of
its own. Both times the user metadatum of the blocked secret and both `key_id`
rows have to stay. Upstream status: not yet proposed.

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (`gcc`, `cc`, `uv` and `python3-config` are not on `PATH`, and
  `/nix/store` holds no compiler, binutils or uv package)
- Virtualenv at `/var/lib/openstack` with all Barbican dependencies, including
  the in-tree vault secret-store plugin and castellan
- `barbican-manage` and `barbican-status` CLIs available via `PATH`
- No WSGI entry script; the service is launched via the
  `barbican.wsgi.api:application` module path

**Unit tests:** barbican ships a `.stestr.conf`, so `nix/lib/service-tests.nix`
runs its suite under stestr (the default path, as for keystone).

**Image contract check:** `tests/container-images/verify_barbican.sh` is the
hard gate — it verifies the CLIs, importability, that the `vault_plugin` and
`castellan.drivers` `vault` stevedore entry points load, that
`barbican.wsgi.api` resolves and binds `application` to something other than
the `None` sentinel, that uwsgi runs and imports `barbican`, that a database
clean-up batch whose commit raises `DBDeadlock` is rolled back, retried and
committed, that the storage index of an OpenBao write is recorded and sent
back with the next read, that a secret metadata write whose statement raises
`DBDeadlock` is rolled back and run again, that the five requests whose
handlers upstream exposes with `template='json'` answer 204 with an empty
body and their 400 and 404 answers carry JSON, that `barbican-manage db clean`
defaults to 500 rows per commit and no pause and pauses after each committed
batch when asked to, that a request whose commit raises leaves a new session
behind, that the clean-up deletes soft-deleted metadata stamped after their
secret together with it and counts the committed batches of a failed run, that a
request that writes below a secret reads its body, locks the secret first and
answers 404 once the secret is deleted, also for a consumer that is registered
again and after a lost project insert, that it answers 500 when the lock fails,
that the clean-up deletes rows that were never soft-deleted
ahead of their soft-deleted secret in batches of their own, except store
metadata, which go with the secret, names each `key_id` among them, and names a
secret that another table blocks, and keeps its rows and the `key_id` of a
secret in an earlier batch,
non-root execution, and the absence of build tools. Both plugin halves are
loaded through their entry-point metadata, which is how Barbican and
Castellan resolve them at runtime. Importing by module path would pass against
the `.py` file on disk while runtime lookup raises stevedore `NoMatches`.
The WSGI check inspects the module instead of importing it: importing
`barbican.wsgi.api` executes `get_api_wsgi_script()`, which reads paste config
from `/etc/barbican/barbican-api-paste.ini`, absent from the bare image. So it
pairs `importlib.util.find_spec` for the module path with an `ast.parse` of the
module source for the `application` symbol. Both pinned releases open with
`application = None` and only rebind it inside a `threading.Lock()` block, so
the check walks into nested statement bodies but stops at every function,
class and lambda boundary — uWSGI looks `application` up as a module global,
and a binding in a nested scope is a different symbol. A module whose only
module-level binding is that sentinel is rejected; otherwise uWSGI binds
`application` to `None` and every request fails.

**Build and verify:**

```bash
nix build .#barbican-2026_1-image && ./result | docker load
bash tests/container-images/verify_barbican.sh barbican:2026.1
```

### neutron

**Location:** `images/neutron/image.nix`, built from the lock
`nix/locks/<release>/neutron/`

The image ships no WSGI entry script. No release ships a `neutron-server`
script. `neutron/wsgi/api.py` is byte-identical at 28.0.1 (2026.1) apart from
one argument 29.0.0 (2026.2) adds, `prog='neutron-api'`, to the `boot_server`
call. Both tags bind a module-level `application` inside a `threading.Lock()`
block, so the neutron-operator launches uWSGI with `--module neutron.wsgi.api`
and lets the process find its configuration through the
`OS_NEUTRON_CONFIG_DIR` and `OS_NEUTRON_CONFIG_FILES` environment variables.
The venv carries the console scripts declared in `pyproject.toml` (28.0.1):
`neutron-db-manage`, `neutron-status`, `neutron-periodic-workers`,
`neutron-ovn-maintenance-worker`, `neutron-ovn-metadata-agent` and
`neutron-ovn-db-sync-util`.

The image stays config-free. The neutron-operator supplies the configuration
through `OS_NEUTRON_CONFIG_DIR` and `OS_NEUTRON_CONFIG_FILES`, and either
points `[DEFAULT] api_paste_config` at the shipped package data file
`/var/lib/openstack/etc/neutron/api-paste.ini` or mounts that file to
`/etc/neutron/api-paste.ini`. That file is byte-identical at both tags.

**Runtime packages:**

| Package | Purpose |
| --- | --- |
| `haproxy` | The metadata agent spawns `haproxy -f <cfg>` per network (`neutron/agent/metadata/driver_base.py`) |
| `iproute2` | `ip`, which that agent uses for `ip netns exec` (`neutron/agent/linux/ip_lib.py`) |
| `procps` | `sysctl`, which that agent runs through `ip netns exec` in every namespace it creates (`IpNetnsCommand.add` in `neutron/agent/linux/ip_lib.py`); without it no network gets its haproxy |
| `openvswitch` | `ovsdb-client`, which `pre_fork_initialize` shells out to (`neutron/common/ovn/utils.py`); without it every API worker dies with `[Errno 2] No such file or directory: 'ovsdb-client'`. Also `ovs-ofctl` and `ovs-vsctl`, which the `ovn-bgp` extension of `neutron-ovn-agent` runs through `neutron/agent/common/ovs_lib.py` to program the BGP bridges |

The four come from `nixpkgs-images`, and their binaries are on the image's
`PATH`. The OVSDB wire protocol is schema-independent, so the client talks to
the OVN 26.03 server.

The virtualenv holds `ovs` 3.7.0 (2026.1) and 3.7.1 (2026.2), whose
`ovs/dns_resolve.py` resolves no hostname without the `unbound` Python module.
The image ships no `unbound` module, so `import unbound` inside the image
raises `ModuleNotFoundError`.
Per decision D9 of issue #898, `OVNCentral` publishes IP addresses in
`status.dbAddress` and `status.internalDbAddress`, and the neutron-operator
renders `[ovn] ovn_nb_connection` and `ovn_sb_connection` from those.

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (`gcc`, `cc`, `uv` and `python3-config` are not on `PATH`, and
  `/nix/store` holds no compiler, binutils or uv package)
- Virtualenv at `/var/lib/openstack` with all Neutron dependencies
- The console scripts listed above available via `PATH`
- No WSGI entry script; the service is launched via the `neutron.wsgi.api`
  module path

**Unit tests:** neutron ships a `.stestr.conf`, so `nix/lib/service-tests.nix`
runs its suite under stestr (the default path, as for keystone), with
`releases/<release>/test-excludes/neutron.txt` and the sandbox exclude list.
No release file excludes a test: the first runs at 27.0.3, 28.0.1 and 29.0.0
(22,093 tests) hit no environment-dependent failure. At roughly 21,000 tests
the suite is the largest in the tree.

**Source patch:**
`patches/neutron/2026.2/0001-count-the-vrf-addresses-of-a-peer-bridge-as-host-addresses.patch`
lets a BGP peer bridge send the addresses of its VRF device to the host. The
`ovn-bgp` agent extension steers everything that arrives on a peer bridge's NIC
to the per-chassis router, except link-local IPv6 and the addresses of `lo` and
of the bridge itself (`_get_flows_for_host_ips` in
`neutron/agent/ovn/extensions/bgp/bridge.py`). The
[BGP Fabric Contract](../networking/bgp-fabric-contract.md) keeps the node's
fabric loopback on the VRF device the peer bridges are enslaved to, so on the
rig of issue #1364 that loopback stopped answering once the extension had
installed its flows, with BGP and BFD still up. The patch adds `master_index`
to `get_devices_info` in `neutron/agent/linux/ip_lib.py`, and the new
`BGPChassisBridge.vrf_ips` returns the global addresses of the bridge's master
when that master is a VRF device. A bridge without a master, or with another
kind of master, keeps its flows, and no option is added. The patch carries new
tests in `neutron/tests/unit/agent/linux/test_ip_lib.py` and
`neutron/tests/unit/agent/ovn/extensions/test_bgp.py`; no upstream test pins
the old set of host addresses. There is no 2026.1 twin, because neutron 28 has
no `ovn-bgp` agent extension. Upstream status: not yet proposed.

**Source patch:**
`patches/neutron/2026.2/0002-resync-the-bgp-bridge-flows-every-five-seconds.patch`
gives the `ovn-bgp` agent extension a periodic flow resync. Upstream writes the
flows of a peer bridge and of the interconnect bridge only from OVSDB events
(a new bridge, a new patch port, the router port MAC in the Southbound
database, a changed interconnect key). `ovs-vswitchd` keeps no flows across a
restart, and the OVN operator runs it in a container of its own, so it
restarts without the agent. On the rig of issue #1364 every bridge came back
with only its default `priority=0 actions=NORMAL` flow, and the floating IP
stayed unreachable while BGP kept announcing it, until the agent was
restarted. A `neutron-bgp-peer-bridges` key written after the agent had
started left the bridge without flows the same way. The patch starts an
`oslo_service.loopingcall.FixedIntervalLoopingCall` with an interval of
5 seconds from the extension's start hook. Each pass creates the bridge
objects of bridges the keys name but the extension does not know yet, and
writes a bridge's bundle again when nothing was applied yet, when the
computed flows changed, or when `ovs-ofctl dump-flows --no-stats` counts
another number of flows than the bundle holds. Each re-apply is logged with
the bridge and the reason. A pass costs one dump per bridge and writes
nothing while the flows are in place. The patch applies on top of 0001,
whose test module it extends with `TestBGPBridgeFlowResync` and
`TestBGPAgentExtensionFlowResync`; no upstream test pins the event-only
behaviour. There is no 2026.1 twin, for the same reason as 0001. Upstream
status: not yet proposed.

**Source patch:**
`patches/neutron/2026.2/0003-leave-complete-bgp-mapping-keys-of-another-writer-alone.patch`
keeps the `ovn-bgp` agent extension from rewriting node keys the OVN operator
wrote. Upstream writes `ovn-bridge-mappings` and
`dynamic-routing-port-mapping` on every event `LocalOVSEvent.run` handles
(`neutron/agent/ovn/extensions/bgp/events.py`), and `CreateLocalOVSEvent`
matches at every agent start. Each start therefore rewrote both keys, the
bridge mappings in sorted order and the port mapping as `<bridge>:<bridge>` in
no fixed order. The OVN operator is the only writer of that row (issue #1364).
It renders the entries of `spec.bridgeMappings` first and the port mapping as
`<bridge>=<bridge>`, so the value on a node depended on which of the two wrote
last. On the rig of the `neutron-bgp-floating-ip` suite the rewrite moved no
patch port and the floating IP kept answering: the patch restores the single
writer and repairs no data-plane fault. With it the extension writes
`ovn-bridge-mappings` only when its entries differ from the desired ones, and
`dynamic-routing-port-mapping` only when its `(port, interface)` pairs, read
with either separator, differ from one pair per peer bridge. A key that lacks
an entry, carries one too many or a malformed one is written as before.
Without a peer bridge and without a port mapping the extension no longer
creates the empty key. The patch carries `GetPortMappingsTestCase` and
`LocalOVSEventRunTestCase` in
`neutron/tests/unit/agent/ovn/extensions/bgp/test_events.py`; no upstream unit
test pins the rewrite. It touches no file of 0001 and 0002. There is no 2026.1
twin, for the same reason as 0001. Upstream status: not yet proposed.

**Image contract check:** `tests/container-images/verify_neutron.sh` is the
hard gate. Its 16 tests cover `neutron-db-manage --help` and
`neutron-status --help`, the importability of `neutron` and of the `ovs` and
`ovsdbapp` client libraries, the presence of `api-paste.ini`, and `--help` on
the four companion console scripts. `ovsdb-client --version` naming Open
vSwitch, `haproxy -v`, `ip -V` and `sysctl --version` prove the four runtime
packages. The remaining tests check non-root execution, the absence of build
tools, and that uwsgi runs and imports `neutron`. Test 13 runs
`neutron-ovn-agent --help`, `ovs-ofctl --version` and `ovs-vsctl --version`,
the binaries a `NeutronMetadataAgent` with `spec.bgp` needs. Test 14 drives the
host-flow computation of patch 0001 with mocks and fails against an unpatched
2026.2 image. Test 15 drives the flow resync of patch 0002: an emptied flow
table gets the bundle again, a bridge that carries its flows gets none, and
the start hook starts one loop at 5 seconds. Test 16 drives the start event of
patch 0003: a row that holds both mapping keys complete gets no write, and a
row whose keys lack the peer bridges gets both. On an image older than
neutron 29 tests 14 to 16 print a SKIP. The WSGI check inspects the module instead of importing it:
importing `neutron.wsgi.api` executes `server.boot_server(api.api_server)`,
which reads the configuration the operator mounts and the bare image does not
carry. So it pairs `importlib.util.find_spec` for the module path with an
`ast.parse` of the module source, and rejects a module whose only module-level
binding of `application` is the `None` sentinel. Pointed at a barbican image,
the script fails in each of its first nine tests.

**Build and verify:**

```bash
nix build .#neutron-2026_1-image && ./result | docker load
bash tests/container-images/verify_neutron.sh neutron:2026.1
```

### cinder

**Location:** `images/cinder/image.nix`, built from the lock
`nix/locks/<release>/cinder/`

The image ships no WSGI entry script. `cinder/wsgi/api.py` is byte-identical at 28.0.0
(2026.1) and 29.0.0 (2026.2), and both tags bind a
module-level `application` inside a `threading.Lock()` block. The
cinder-operator launches uWSGI with
`--module cinder.wsgi.api:application` and `--pyargv "--config-dir <dir>"`,
because `initialize_application()` reads `CONF(sys.argv[1:])`.

The venv carries the nine console scripts declared in `pyproject.toml`
(28.0.0): `cinder-api`, `cinder-backup`, `cinder-manage`, `cinder-rootwrap`,
`cinder-rtstool`, `cinder-scheduler`, `cinder-status`, `cinder-volume` and
`cinder-volume-usage-audit`; at 29.0.0 it carries the `s3`, `gcs` and `swift`
extras of `releases/2026.2/extra-packages.yaml`. `image.nix` adds the five
state directories under `/var/lib/cinder`, empty and owned by UID/GID 42424
together with `/var/lib/cinder` itself, and installs `cinder-amqp-ready` at
`/var/lib/openstack/bin/cinder-amqp-ready` with mode 0555. The root helper's
`sudo` comes from `nix/lib/service-image.nix`.

The image stays config-free. The package data files `api-paste.ini`,
`resource_filters.json`, `rootwrap.conf` and `rootwrap.d/volume.filters` are
installed under `/var/lib/openstack/etc/cinder/` at both tags, declared under
`[tool.setuptools.data-files]` in `pyproject.toml` at 28.0.0 and 29.0.0.
Nothing in `images/cinder/image.nix` copies `etc/cinder/` by hand, and the contract script asserts the four files. The
cinder-operator points `api_paste_config` and `resource_query_filters_file` at
those absolute paths.

**Runtime packages:**

| Package | Purpose |
| --- | --- |
| `nfs-utils` | `mount.nfs`, which `NfsDriver.do_setup` probes for through the root helper (`cinder/volume/drivers/nfs.py`) and raises `NfsException` without. Under the restricted posture the pod never mounts and the probe's non-zero exit is tolerated, but the binary has to exist. nixpkgs installs it into `bin/`, so the image links `/usr/sbin/mount.nfs`, the path the probe names, to it |
| `qemu-utils` | `qemu-img`, which create-from-image, clone and extend shell out to (`fetch_to_raw`, `resize_image`, `convert_image` in `cinder/image/image_utils.py`), along with the LUKS qcow2 pre-create in `cinder/volume/drivers/remotefs.py` |
| `ceph-client` | `ceph`, `rbd` and `rados`, the `client` output of nixpkgs' ceph. The RBD volume driver (`cinder/volume/drivers/rbd.py`) runs `ceph mon dump --format=json` in `_get_mon_addrs`, `rbd import` in `_create_encrypted_volume` and `_copy_image_to_volume`, `rbd export` in `copy_volume_to_image` and `rbd status` in `_get_image_status`. The Ceph backup driver (`cinder/backup/drivers/ceph.py`) pipes `rbd export-diff` into `rbd import-diff` in `_rbd_diff_transfer` |
| `rados`, `rbd` | The modules of `nix/pkgs/ceph-bindings.nix`. Both drivers import them behind a guard, and `check_for_setup_error` raises "rados and rbd python libraries not found" without them (`VolumeBackendAPIException` in the volume driver, `BackupDriverException` in the backup driver) |
| `sudo` | The root helper is `sudo cinder-rootwrap` and the image carries no sudoers entry. `sudo` comes from `nix/lib/service-image.nix` |

**Ceph client:** the image writes the `ceph-bindings.pth` of the
[glance](#glance) section. The client is Ceph 20.2.4 (Tentacle) from
`nixpkgs-images`. The image creates no `ceph` system user and no
`/var/lib/ceph` or `/var/log/ceph`, because nothing reads them: the
`ceph.conf` the cinder-operator renders for an RBD backend sets
`log_file = /dev/null` and an admin socket under `/tmp`. The cipher pin
belongs to the lab's Ceph (decision D7 of issue #1338), and the image does not
set it.

**Source patch:**
`patches/cinder/2026.1/0001-nfs-run-qemu-img-info-as-the-service-user.patch`
and its 2026.2 twin flip the one `run_as_root=True` in
`NfsDriver._qemu_img_info` to `run_as_root=False`. `_qemu_img_info_base` in
`cinder/volume/drivers/remotefs.py` then follows `nas_secure_file_operations`
for that call, like every other file operation of the driver. Upstream forced
root in commit `dbc9c7ca59` (2017) for files a Nova instance had attached;
under the restricted posture of decision D3 of issue #979 there is no root to
fall back to, and every file is owned by the service user.

The flip is necessary but not sufficient, and the cinder-operator of issue
#987 owes the other half. `_qemu_img_info_base` resolves
`run_as_root or self._execute_as_root`, and `_execute_as_root` starts out
`True`: only `NfsDriver.set_nas_security_options` clears it, and only when
`nas_secure_file_operations` resolves to `true`. The option defaults to
`auto`, which resolves to `true` only for a new install that can write
`.cinderSecureEnvIndicator` onto the share, and to `false` for every existing
one. The operator therefore has to write `nas_secure_file_operations = true`
explicitly; without it `qemu-img info` still goes through
`sudo cinder-rootwrap`, which has no sudoers entry, and every
create-from-image, clone and extend fails. The patches reach the image as the
[glance](#glance) section describes: the lock's `sources.json` lists them, and
`nix/lib/python-env.nix` applies them to the fetched source of the image, the
unit tests and the e2e images alike. Cinder's
`test_copy_volume_from_snapshot` keeps expecting `run_as_root=True` and stays
green, because its test driver never calls `set_nas_security_options` and
`_execute_as_root` keeps its default `True`, so the patch carries no test
hunk. Upstream status: not yet proposed.

`patches/cinder/2026.1/0002-create-from-image-run-qemu-img-as-the-service-user.patch`
and its 2026.2 twin flip two more forced-root `qemu-img info`
calls. Both sit above the NFS driver on the create-from-image path and neither
goes through it, so the flip in `0001` never reaches them.
`CreateVolumeFromSpecTask._create_from_image_cache_or_download`
(`cinder/volume/flows/manager/create_volume.py`) inspects the image it has just
downloaded with `image_utils.qemu_img_info(tmp_image)`, whose `run_as_root`
defaults to `True`. `fetch_verify_image` (`cinder/image/image_utils.py`)
inspects the same file through `get_qemu_data(image_id, has_meta, format_raw,
dest, True)`, which passes the flag positionally. In both cases the file is the
temporary copy the service itself wrote into `image_conversion_dir`, owned by
UID 42424, so reading it as root gains nothing. The two calls fail differently
where `sudo cinder-rootwrap` has no sudoers entry: the manager call raises the
`ProcessExecutionError` uncaught and every create-from-image ends in `error`
status, while `fetch_verify_image` swallows it. `get_qemu_data` reads a failing
`qemu-img` as "qemu-img is not installed", returns `None` for a raw image and
skips the backing-file and data-file checks the function exists for, and raises
`ImageUnacceptable` for every other disk format. Three upstream tests in
`cinder/tests/unit/test_image_utils.py` pin the `fetch_verify_image` argument
and move with it, so this patch does carry test hunks; no upstream test pins
the manager call. `tests/container-images/verify_cinder.sh` asserts both call
sites against the built image. Upstream status: not yet proposed.

`patches/cinder/2026.1/0003-tests-collect-garbage-before-the-backup-tpool-size-tests.patch`
is test-only. `BackupTestCase.test_default_tpool_size` and `test_tpool_size`
assert that eventlet's native thread pool is empty before and after they build
a `BackupManager`. The Ceph backup driver tests leave os-brick
`RBDVolumeIOWrapper` objects to the garbage collector, and a collected wrapper
closes itself: `close()` flushes, the flush reaches the image through a
`tpool.Proxy`, and that starts the pool's 20 threads. A collection between the
two assertions fails the test with "Second list contains 20 additional
elements", as it did once in `test-service-images (cinder, 2025.2)` on
2026-10-01. Both tests now start with `gc.collect()` and `tpool.killall()`, so
every such finalizer has run before the first assertion; the assertions are
unchanged. The patch changes nothing at runtime. Upstream status: not yet
proposed; master replaced both tests when the backup service moved to native
threads (`c07c49c586`). Cinder 29.0.0 carries that commit, so 2026.2 needs no
twin.

`patches/cinder/2026.2/0004-tests-collect-garbage-before-tpool-killall.patch`
and its 2026.1 twin
`patches/cinder/2026.1/0005-tests-collect-garbage-before-tpool-killall.patch`
(the same hunks, cut from 28.0.0) are test-only as well. The base `TestCase`
cleanup calls `tpool.killall()` after every test, so each test that uses the
pool starts its threads again in `tpool.setup()`. When a garbage collection
finalizes one of the leaked `RBDVolumeIOWrapper` objects during that setup,
the wrapper's flush runs through `tpool.execute()` before the pool can answer
it: on the thread in `setup()` the reply reader is not spawned yet, and on a
pool thread that is still starting, the flush waits on an eventlet hub of its
own. The stestr worker hangs, and `test-service-images (cinder, 2026.2)` ran
into its 90-minute timeout in 6 of 48 runs between 2026-10-06 and 2026-10-22
(2026.1: 3 of 91 since 2026-09-21). The patches run `gc.collect()` in the
cleanup before `tpool.killall()` whenever the test started the pool, so such
wrappers are finalized on the test's own thread while the pool still answers.
The suite takes about 13 % longer (448 s against 397 s on four cores), and the
patches change nothing at runtime. For 2026.1, `0003` stays, because the
cleanup does not collect the garbage of tests that never start the pool.
Upstream status: not yet proposed for 28.0.0 or 29.0.0.

`patches/cinder/2026.1/0004-scheduler-fall-back-to-the-service-registry-for-backup-hosts.patch`
and its 2026.2 twin
`patches/cinder/2026.2/0003-scheduler-fall-back-to-the-service-registry-for-backup-hosts.patch`
(the same hunks, cut from 29.0.0) let the scheduler place a backup before
the backup service has reported itself. Since
the backup-host-selection series (upstream `acfc87e201` and its successors,
Stein), `HostManager._get_available_backup_service_host` in
`cinder/scheduler/host_manager.py` picks the host from
`backup_service_states`, which only the capability report a backup service
publishes over an RPC fanout fills: once from `init_host`, then every
`backup_driver_stats_polling_interval` (60 s). A scheduler that starts in the
same second as the backup service misses the first report, and a first
report sent while the backup driver still initializes carries
`backend_state: False`; either way the scheduler holds no usable backup
service until the next report, and `create_backup` in
`cinder/scheduler/manager.py` answers every backup in between with
`Service not found for creating backup`, the backup goes to `error`, and the
volume returns to `available`. CI run 39046784189 hit that window 21 s after
the processes started, in `cinder-backup-nfs` step 6, and a user who backs
up a volume in the first minute after a cold start of the control plane hits
it the same way. With the patch, `_get_any_available_backup_service` falls
back to the service registry (`objects.ServiceList.get_all_by_topic` for
`cinder-backup`, filtered by availability zone and `is_up`) when no report
names a ready service and no driver was asked for, which is what restore and
delete read in `cinder/backup/api.py` and what the scheduler read before the
reports existed; a report, once received, keeps precedence. No upstream test
pins the capability-only behaviour, so the patch adds six tests to
`HostManagerTestCase` in `cinder/tests/unit/scheduler/test_host_manager.py`
for the fallback, its availability-zone and heartbeat filters, the cluster
name, the driver case and the empty registry.
`tests/container-images/verify_cinder.sh` asserts both halves against the
built image with mocks: an empty report set resolves to the registered
service, and a report wins without consulting the registry. Upstream status:
not yet proposed.

`patches/cinder/2026.2/0005-service-stop-the-coordinator-after-the-rpc-servers-drained.patch`
and its 2026.1 twin
`patches/cinder/2026.1/0006-service-stop-the-coordinator-after-the-rpc-servers-drained.patch`
(the same hunks, cut from 28.0.0) keep the coordinator of a cinder-volume or
cinder-backup until the RPC handlers it dispatched have finished.
`Service.stop()` in `cinder/service.py` stops the RPC servers and then
`coordination.COORDINATOR`, one call after the other, while the handlers the
servers dispatched before run on until `Service.wait()` returns from
`rpcserver.wait()`. A handler that takes a coordination lock in that window
fails with `LockCreationFailed: Coordinator uninitialized.`: a create through
`NfsDriver.create_volume` leaves its volume in `error`, a delete through
`NfsDriver.delete_volume` in `error_deleting`, which the API refuses to delete
again and no startup cleanup revisits. Every graceful stop of a cinder-volume
opens the window, the Recreate rollout of an upgrade among them: CI run
40409391608 left a volume of `cinder-upgrade-broker-pod-kill` undeletable that
way, and a local rerun caught a create failing 4.4 s after the SIGTERM of the
2026.1 cinder-volume. The patch moves `COORDINATOR.stop()` into
`Service.wait()`, after the three `rpcserver.wait()` calls. No upstream test
pins where the coordinator stops, so the patch adds
`test_service_stop_keeps_coordinator_until_rpcserver_drained` to
`ServiceTestCase` in `cinder/tests/unit/test_service.py`.
`tests/container-images/verify_cinder.sh` drives `stop()` and `wait()` against
the built image with a mocked RPC server and coordinator and asserts the
order. Upstream status: not yet proposed.

`patches/cinder/2026.1/0007-set-a-volume-to-error-when-its-create-loses-the-database.patch`
and its 2026.2 twin
`patches/cinder/2026.2/0006-set-a-volume-to-error-when-its-create-loses-the-database.patch`
keep a volume out of `creating` when the database goes away during its create.
The manager's flow starts with `ExtractVolumeRefTask`, which refreshes the
volume. When that fails on the lost database, its revert returns at once, no
later task ran, and the volume stays in `creating`, where no user can delete
it, until cinder-volume restarts. A later task gets no further:
`common.error_out` saves the status once and logs the failure. The patch sets
the volume to `error` when the task's failure is a `DBConnectionError`, and
`error_out` saves with retries whose waits add up to 254 seconds. A
`VolumeNotFound` still reverts to nothing. Random chaos found this: a
`mariadb-pod-kill` hit a volume between the API's commit and cinder-volume's
refresh, and dizzy's teardown failed on it. No upstream test pins either path,
so the patch adds `VolumeCreateLostDatabaseTestCase` to
`cinder/tests/unit/volume/flows/test_create_volume_flow.py`.
`tests/container-images/verify_cinder.sh` drives the revert against the built
image. Upstream status: not yet proposed.

`patches/cinder/2026.1/0008-retry-the-worker-entry-when-the-database-is-lost.patch`
and its 2026.2 twin
`patches/cinder/2026.2/0007-retry-the-worker-entry-when-the-database-is-lost.patch`
keep an RPC call from being dropped when the database is gone as it arrives.
`set_workers` claims the resource's row in the workers table before
`create_volume` of the scheduler or of the volume manager runs. Upstream lets
the `DBConnectionError` of that read escape: the method never runs, the message
is consumed, no flow exists whose revert could end the create, and the volume
stays in `creating` until a cleanup of the workers table. The patch above does
not reach this path, because its retried `error_out` belongs to the flow. The
patch retries `set_worker` on a `DBConnectionError` with the same 254-second
budget; until an attempt succeeds, no worker is set, so each attempt reads the
row again. Random chaos found this: a create sent during a RabbitMQ pod failure
blocked in the API's cast, and the late cast reached the scheduler during the
MariaDB pod failure that followed. No upstream test pins a lost database in
`set_worker`, so the patch adds three tests to
`cinder/tests/unit/objects/test_cleanable.py`.
`tests/container-images/verify_cinder.sh` drives `set_worker` against the built
image. Upstream status: not yet proposed.

`patches/cinder/2026.1/0009-bound-the-keystone-session-of-the-quota-project-lookup.patch`
and its 2026.2 twin
`patches/cinder/2026.2/0008-bound-the-keystone-session-of-the-quota-project-lookup.patch`
bound the session the quota code looks a project up through. Upstream
`_keystone_client` (`cinder/api/api_utils.py`) builds it from the TLS options
of `[keystone_authtoken]` and passes no timeout, and no option of `cinder.conf`
reaches it, so a lookup whose Keystone stops answering holds the API worker for
the kernel's retransmission limit, about 15 minutes (#1799). The patch passes
`[keystone_authtoken] http_connect_timeout`, which the cinder-operator renders
as `10`; the lookup passes no retries and fails after 10 seconds. With the
option unset the session gets `timeout=None`, as upstream. No upstream test pins
the session arguments, so the patch adds two tests to
`cinder/tests/unit/test_quota_utils.py` that assert the `timeout` argument with
the option set and unset. `tests/container-images/verify_cinder.sh` drives
`_keystone_client` against the built image with `http_connect_timeout = 7` and
with the option unset. Upstream status: not yet proposed.

**Readiness probe:** `images/cinder/cinder-amqp-ready` is the exec readiness
probe of the cinder-scheduler, cinder-volume and cinder-backup processes
(decision D2 of issue #979). None of the three serves an HTTP port, so
readiness here is "a process of this container holds a socket established to
the message broker port", the semantics of kolla's `healthcheck_port`. The
script reads `/proc/net/tcp` and `/proc/net/tcp6` and skips a table that does
not exist. It exits 0 and prints `established to broker port <n>` when a row
in state `01` has a remote port equal to `CINDER_AMQP_PORT` (default `5672`)
**and** an inode one of the container's own processes holds; otherwise it
exits 1 and prints `no established connection to broker port <n>`. The inode
match is what keeps the answer local: `/proc/net/tcp*` is scoped to the
network namespace every container of a pod shares, so the row alone would let
one healthy connection report ready for every co-located cinder process.
A process counts as the container's own when it shares the probe's mount
namespace, which a container keeps to itself whatever the pod spec says:
`shareProcessNamespace: true` lists the mates' processes in `/proc`, and the
probe walks past them. The probe cannot see a broker that died without a
`FIN` or an `RST` — that socket stays `ESTABLISHED` until the TCP
keepalive expires, long after oslo.messaging's heartbeat gave up on it — so
like `healthcheck_port` it answers "the connection exists", not "the broker
answers". A `CINDER_AMQP_PORT` that is not a port number — not a number at
all, or a number outside `1`–`65535`, such as the `0` an unset field renders
as — exits with a one-line message naming the variable but not its value, and
not with a traceback: kubelet copies an exec probe's output verbatim into the
`Unhealthy` event, and the key this misconfiguration is confused with carries
the broker password. Refusing the out-of-range value is what keeps it from
reading as a broker outage, the message a port no row can match would print
for the life of the deployment. It needs no capability and no writable
filesystem. The cinder-operator of issue #987 wires it as
`readinessProbe.exec.command: ["/var/lib/openstack/bin/cinder-amqp-ready"]`.

**State directories:** `/var/lib/cinder` is `[DEFAULT] state_path`. `mnt` and
`backup_mount` are the two os-brick mount bases (`nfs_mount_point_base`,
`backup_mount_point_base`), `conversion` is `image_conversion_dir`, `tmp` is
`[oslo_concurrency] lock_path`, and `coordination` is the tooz `file://`
directory (decisions D2 and D12 of issue #979). The cinder-operator mounts an
`emptyDir` over `/var/lib/cinder` under `readOnlyRootFilesystem`. The five
directories in the image are what a plain `docker run` gets.

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (`gcc`, `cc`, `uv` and `python3-config` are not on `PATH`, and
  `/nix/store` holds no compiler, binutils or uv package)
- Virtualenv at `/var/lib/openstack` with all Cinder dependencies
- The nine console scripts and `cinder-amqp-ready` available via `PATH`
- No WSGI entry script; the API is launched via the
  `cinder.wsgi.api:application` module path
- `sudo` present with no sudoers entry

**Unit tests:** cinder ships a `.stestr.conf`, so `nix/lib/service-tests.nix`
runs its suite under stestr. Both releases carry an exclude file. The 2026.1
file records the 13 `TestFormatInspectors` failures of its first run (they
build their fixture images with `qemu-img create` and died with exit status
127) and does not exclude them: six of the 13 are the safety checks between a
tenant-uploaded image and the volume host, and this run is the only gate in
the pipeline that runs them, so the test run carries `qemu-utils` instead.
`releases/2026.1/test-excludes/cinder.txt` excludes one test,
`test_put_container_disabled`, which passes upstream only because tox runs
unprivileged and `os.makedirs` raises `PermissionError`, whereas the
Docker build container of the first runs ran it as root; the first run of the 28.0.0 suite counted 18,076
tests. `releases/2026.2/test-excludes/cinder.txt` keeps that one pattern, and
the first run of the 29.0.0 suite counted 19,003 tests with no failure (18,984
passed, 19 skipped).

**Image contract check:** `tests/container-images/verify_cinder.sh` is the
hard gate. Its 16 test functions cover `cinder-manage --version` and
`cinder-status --help`, the importability of `cinder` and of `cinder.wsgi.wsgi`
together with the driver and backend libraries (`os_brick`, castellan's
Barbican key manager, `boto3`, `tooz`, `taskflow`, `oslo_privsep`), the four
package data files, and `--help` on `cinder-scheduler`, `cinder-volume`,
`cinder-backup` and `cinder-api`. `mount.nfs` being present and executable,
`qemu-img --version`, `sudo --version` and a refused `sudo -n true` prove the
runtime tools. The Ceph test, which runs right after it as test 16, runs the
bindings checks of the [glance](#glance) Test 13. After
`cinder.objects.register_all()`, the guard attributes `rados` and `rbd` of
`cinder.volume.drivers.rbd` and `cinder.backup.drivers.ceph` must not be
`None`. `ceph --version` and
`rbd --version` must print a line starting with `ceph version `; the script
logs that line for the cipher revisit of decision D7 of issue #1338 and
asserts no version. `rbd help export-diff` and `rbd help import-diff` must exit
0, and `ceph --conf /nonexistent --connect-timeout 1 mon dump` must fail fast
with `error calling conf_read_file`, which is what a cinder-volume pod with a
broken `ceph.conf` shows. An image without `ceph-bindings.pth` fails the `.pth`
and import assertions while the tools still run. The probe test covers its presence and
executability, the exit 1
that names port 5672 in a bare container, that it honours
`CINDER_AMQP_PORT=1`, that a `CINDER_AMQP_PORT` carrying a URL is refused
without a traceback, the exit 0 against a connection the container itself
holds, and the exit 1 against the same connection seen from a second
container joined to its network namespace. The two patch tests inspect
resolved values. The first reads the value
`_qemu_img_info_base` resolves: `run_as_root` has to come out `False` once
`_execute_as_root` is `False`, and `True` on the constructor default, which
is the configuration dependency the operator has to satisfy. The second
covers the create-from-image path: the `run_as_root` with which the volume
manager (`CreateVolumeFromSpecTask._create_from_image_cache_or_download`) and
`image_utils.fetch_verify_image` inspect the downloaded image has to come out
`False`. The remaining tests check non-root execution, the absence of build
tools, that uwsgi runs and imports `cinder`, and the five state directories,
empty and owned by
42424 along with their parent. The WSGI check
inspects `cinder.wsgi.api` instead of
importing it: an import runs `initialize_application()` at module level and
dies with `oslo_service.wsgi.ConfigNotFound` in a bare image. So it pairs
`importlib.util.find_spec` with an `ast.parse` of the module source, and
rejects a module whose only module-level binding of `application` is the
`None` sentinel. Pointed at a neutron image, the script fails tests 1 to 11,
15 and 16, and passes only the three shared checks (non-root, no build tools,
uwsgi).

**Build and verify:**

```bash
nix build .#cinder-2026_1-image && ./result | docker load
bash tests/container-images/verify_cinder.sh cinder:2026.1
```

### nova

**Location:** `images/nova/image.nix` and `images/nova/novnc.json`, built
from the lock `nix/locks/<release>/nova/`

The image carries the noVNC console assets `nova-novncproxy` serves. It is
built from nova 33.0.0 (2026.1) and 34.0.0 (2026.2) and ships no WSGI entry
script. The nova-operator
of issue #1017 launches uWSGI on the module paths
`nova.wsgi.osapi_compute:application` for the compute API and
`nova.wsgi.metadata:application` for the metadata API, and passes the
configuration through `OS_NOVA_CONFIG_DIR` and `OS_NOVA_CONFIG_FILES`
(decision D1 of issue #1014). Both modules build their application at import
time through `wsgi_app.init_application`, so importing either one inside a
bare image raises `ConfigFilesNotFoundError`. At 33.0.0 both also call
`monkey_patch.patch(backend='threading')` at import.

The venv carries `pyroute2`, the one `pip_packages` entry of the 2026.2
release, and the eleven console scripts declared in `[project.scripts]` of
`pyproject.toml` (33.0.0): `nova-compute`, `nova-conductor`, `nova-manage`,
`nova-novncproxy`, `nova-policy`, `nova-rootwrap`, `nova-rootwrap-daemon`,
`nova-scheduler`, `nova-serialproxy`, `nova-spicehtml5proxy` and
`nova-status`. `image.nix` adds `openssl` (see the runtime packages below),
the noVNC tree at `/usr/share/novnc`, the two state directories under
`/var/lib/nova`, empty and owned by UID/GID 42424 together with
`/var/lib/nova` itself, and `nova-amqp-ready` at
`/var/lib/openstack/bin/nova-amqp-ready` with mode 0555.

The image stays config-free. The package data files `api-paste.ini`,
`rootwrap.conf` and `rootwrap.d/compute.filters` are installed under
`/var/lib/openstack/etc/nova/` at both tags, declared under
`[tool.setuptools.data-files]` in `pyproject.toml` at 33.0.0 and 34.0.0.
`api-paste.ini` and `rootwrap.conf` are byte-identical at both tags.
Nothing in `images/nova/image.nix` copies `etc/nova/` by hand, and the
contract script asserts the three files.

**Runtime packages:**

| Package | Purpose |
| --- | --- |
| `sudo` | The root helper `nova-rootwrap` is a compute-side tool, and the image carries no sudoers entry. `sudo` comes from `nix/lib/service-image.nix` |
| `openssl` | `openssl`, which nova-api runs as `openssl req` and `openssl pkcs12` to create an x509 keypair (`generate_winrm_x509_cert` in `nova/crypto.py`); without it `POST /os-keypairs` with `"type": "x509"` answers 500 with `[Errno 2] No such file or directory: 'openssl'`. It comes from `nixpkgs-images` and is on the image's `PATH` |

`qemu-utils` and `libvirt0` stay out (decision D14 of issue #1014). The
control-plane roles convert no images, and the fake driver of issue #1018
needs no libvirt: `nova.virt.fake` imports without it.

**noVNC pin:** `images/nova/novnc.json` holds `version`, the upstream tag
`v1.7.0`, `rev`, the commit that tag resolves to, and `hash`, the NAR hash of
that commit's tree, which `make nix-lock` writes. `v1.7.0` is an annotated
tag; `rev` points to the commit it names. The build fetches
by commit and hash with `fetchFromGitHub` and compares the version of the
fetched `package.json` with the pin. A tree that disagrees fails the build
with `novnc.json: version <tag> does not match package.json`, so a bump that
moved one key and left the other behind stops there instead of shipping old
assets under a new version.

Nine paths are copied: `app/`, `core/`, `vendor/`, `vnc.html`,
`vnc_lite.html`, `defaults.json`, `mandatory.json`, `package.json` and
`LICENSE.txt`. `vnc_lite.html` is the page `[vnc] novncproxy_base_url` names
(decision D8 of issue #1014; the tree ships no `vnc_auto.html`) and it imports
`core/rfb.js`. `vnc.html` loads `app/ui.js`, which reads `defaults.json`,
`mandatory.json` and `package.json`, the version the console shows. `vendor/`
carries pako, the inflate library `core/` imports. `LICENSE.txt` is the
licence notice of the assets: MPL-2.0 for the core library, plus the licences
it lists for the bundled parts. The tests, the docs, `po/`, `snap/`, `utils/`
and the lint configuration are not copied.

The fetch is a fixed-output derivation, so it needs no GitHub token. Renovate
tracks `version` and `rev` through one custom manager (`github-tags` on
`novnc/noVNC`, regex versioning for the leading `v`), whose single
`matchStrings` entry spans the two adjacent keys, so the tag and the commit
move in one PR. Renovate leaves `hash` stale, so `nix-lock-check` fails the PR
until `make nix-lock` is pushed to its branch. Majors are disabled; minors and
patches wait the 3-day cooldown and are not automerged, because the console
page is user-facing and no e2e suite loads it before issue #1018. Digest
updates are disabled too: a tag moved upstream to another commit is not a
release, and the pin stays on the reviewed commit.
`tests/unit/renovate/novnc_pin_custommanager.bats` replays the regex over
`novnc.json`, checks the three rules, and resolves `refs/tags/v1.7.0^{}`
upstream when it has network access, which is where a moved tag shows up.

**Readiness probe:** `images/nova/nova-amqp-ready` is the exec readiness probe
of the nova-scheduler and nova-conductor processes (decision D1 of issue
#1014). Neither serves an HTTP port, so readiness here is "a process of this
container holds a socket established to the message broker port", the
semantics of kolla's `healthcheck_port`. The script is cinder's
`cinder-amqp-ready` with `NOVA_AMQP_PORT` in place of `CINDER_AMQP_PORT`, same
default of `5672` and same semantics; the two images are independent build
contexts, so each carries its own copy, and
`tests/unit/images/amqp_ready_probe_copies.bats` fails when the code of the
two copies drifts apart. It reads `/proc/net/tcp` and
`/proc/net/tcp6`, skips a table that does not exist, and exits 0 with
`established to broker port <n>` when a row in state `01` has a remote port
equal to `NOVA_AMQP_PORT` **and** an inode one of the container's own
processes holds. Otherwise it exits 1 with `no established connection to
broker port <n>`. It walks the processes' descriptors only once a table holds
such a row, and stops at the first socket of its own, because the walk is the
expensive half on a service running a worker per CPU. The inode match is what
keeps the answer local:
`/proc/net/tcp*` is scoped to the network namespace every container of a pod
shares, so the row alone would let one healthy connection report ready for
every co-located nova process. A process counts as the container's own when it
shares the probe's mount namespace, which a container keeps to itself whatever
the pod spec says. A `NOVA_AMQP_PORT` that is not a port number, including the
`0` an unset field renders as, exits with a one-line message naming the
variable but not its value: kubelet copies an exec probe's output verbatim
into the `Unhealthy` event, and the key this misconfiguration is confused with
carries the broker password. Like `healthcheck_port`, the probe answers "the
connection exists", not "the broker answers": a broker that died without a
`FIN` or an `RST` leaves the socket `ESTABLISHED` until the TCP keepalive
expires. It needs no capability and no writable filesystem. The nova-operator
wires it as
`readinessProbe.exec.command: ["/var/lib/openstack/bin/nova-amqp-ready"]`.

**State directories:** `/var/lib/nova` is `[DEFAULT] state_path`, where a
compute stores its node identity `compute_id`. `tmp` is
`[oslo_concurrency] lock_path`, and `instances` is `instances_path`, whose
default `$state_path/instances` a compute expects to exist. The nova-operator
mounts an `emptyDir` over `/var/lib/nova`, so the two directories in the image
are what a plain `docker run` gets.

**Source patch:**
`patches/nova/2026.1/0001-do-not-leave-deleting-behind-when-a-server-delete-fails.patch`
and its 2026.2 twin keep a server deletable after a delete failed. Upstream's
`API._delete` saves the task state `deleting` first. With the compute service
reported down it deletes locally, and when a call to Neutron, Cinder or
Placement fails, the user gets the error and the server keeps that task state.
Once the service reports again, every later delete answers 204 and does
nothing until nova-compute restarts. `_init_instance` has the same gap for the
deletion it restarts at service start. The patch clears the task state in both
places, so the next delete reaches the compute service. Nightly random chaos
found the defect (issues #1575, #1581, #1582 and #1583): a MariaDB outage is
enough, because nova-compute misses its service reports while the database is
down and the Neutron call fails in the same outage.
`test_init_instance_stuck_in_deleting_raises_exception` moved with the patch,
`test_delete_failed_local_delete_clears_task_state` is new, and
`verify_nova.sh` drives a failing local delete in the built image. Upstream
status: not yet proposed.

**Source patch:**
`patches/nova/2026.1/0002-clean-up-after-a-failed-volume-attach-or-detach.patch`
and its 2026.2 twin keep a volume usable after an attach or a detach failed
during a Cinder outage. The conductor creates the Cinder attachment, which
reserves the volume, and casts the attach to the compute service. When the
attach fails there, upstream's `ComputeManager._attach_volume` deletes the
attachment and then destroys the block device mapping. The delete retries a
500 or 504 five times without a wait and a connection failure not at all, so
while Cinder is without its database the attachment stays and the mapping
goes. No detach and no server delete finds it, and the volume stays
`reserved` or `attaching`, which Cinder refuses to delete. The conductor
destroys the mapping without deleting the attachment when the cast or the
instance action fails after Cinder created it. A detach has the opposite gap:
the API sets the volume to `detaching`, and when the compute service's first
Cinder call fails, nothing rolls that back, so every later detach answers 400
until the server is deleted. The patch deletes the attachment in both attach
rollbacks and rolls a failed detach back to `in-use` through
`compute_utils.call_cinder_with_retries`, which retries a 5xx or a connection
failure with waits that add up to 254 seconds, the bound of cinder patch
0007. Nightly random chaos found the attach gap (issues #1599, #1600 and
#1602): `cinder-mariadb-partition` cut the Cinder API from its database
while an attach was in flight. A local replay of that fault under attach and
detach load reproduced both gaps on the published image. The upstream attach
and detach tests pass unchanged. The patch adds
`CallCinderWithRetriesTestCase`,
`test_attach_volume_raises_new_flow_retries_attachment_delete`,
`test_detach_volume_rolls_back_detaching` and
`test_attach_volume_cast_fails_deletes_attachment`, and `verify_nova.sh`
drives the three cleanups in the built image. Upstream status: not yet
proposed.

**Source patch:**
`patches/nova/2026.1/0003-retry-the-error-state-of-a-failed-delete-when-the-database-is-lost.patch`
and its 2026.2 twin keep a server deletable after its delete failed on
nova-compute during a database outage. When `_delete_instance` fails,
upstream's `ComputeManager.terminate_instance` writes the ERROR state once,
and the `reverts_task_state` decorator clears the task state once. Both writes
go through nova-conductor, which answers a lost database with a `RemoteError`
of type `DBConnectionError`. In an outage both writes fail and the server
keeps the task state `deleting`. Every later delete then answers 204 and does
nothing until nova-compute restarts. Patch 0001 covers only the API's local
delete and the deletion that nova-compute resumes at service start. The patch
makes the ERROR write clear the task state as well and runs it through
`compute_utils.call_with_db_retries`. That helper retries a lost database with
waits that add up to 254 seconds, the bound of `call_cinder_with_retries` from
patch 0002, and passes every other error to the caller on the first attempt.
Each wait holds one RPC worker of nova-compute, so no wait is longer than 16
seconds, and the next attempt follows within 16 seconds once the database is
back.
Only this write of a failed delete is retried. Once it succeeds, the server is
ERROR with no task state, its fault records the error of the delete, and the
next delete reaches nova-compute again. A local replay of the random chaos run
on #1598 (seed 41807396659) found the defect: `mariadb-pod-failure` started
five seconds after a server delete, the delete's Neutron call failed in the
outage, and both writes failed with it. The patch adds
`CallWithDBRetriesTestCase`,
`test_terminate_instance_retries_error_state_after_lost_database`,
`test_terminate_instance_error_state_gives_up_after_lost_database` and
`test_terminate_instance_error_state_instance_gone`.
`test_run_terminate_deallocate_net_failure_sets_error_state`,
`test_instance_termination_exception_sets_error`, `test_quotas_failed_delete`
and `test_state_revert` pass unchanged, and `verify_nova.sh` drives a failed
delete through a lost database in the built image. Upstream status: not yet
proposed.

**Source patch:**
`patches/nova/2026.1/0004-wait-for-keystone-and-placement-while-nova-compute-starts.patch`
and its 2026.2 twin keep nova-compute running when it starts while Keystone or
Placement does not answer. Upstream's `ComputeManager.__init__` creates its
Placement client at start, and the client's version discovery takes a token
from Keystone and asks Placement for its versions. A refused or dropped
connection, a 5xx from Keystone or a Placement that does not answer ends the
process, and the kubelet restarts the container. The patch creates the client
through `compute_utils.call_until_placement_answers`, which retries those
errors with waits of 2, 4 and 8 seconds, then 16 seconds, and logs a warning
for each failed attempt. Like the wait for nova-conductor that runs just
before it, the wait has no bound. It holds no lock and no RPC worker, and a
bound would only hand the start to the kubelet's back-off. A 401, a missing
endpoint, a TLS error and every other configuration error still end the start
on the first attempt. Only nova-compute creates the client at start, and the
other services create the shared client on first use. The e2e-chaos-random job
of pull request #1607 found the defect: it drew `nova-fake-compute-pod-kill`
and `mariadb-pod-kill` into one step, the new nova-compute asked Keystone for
a token while Keystone could not reach its database, and the restart failed
the `no-restarts` check. The patch adds `CallUntilPlacementAnswersTestCase`,
`test_init_waits_for_keystone_and_placement` and
`test_init_fails_on_rejected_placement_credentials`. No upstream test pins the
old construction, and `verify_nova.sh` starts a `ComputeManager`
through a refused Keystone and a Placement without versions in the built
image. Upstream status: not yet proposed.

**Source patch:**
`patches/nova/2026.1/0005-retry-the-revert-of-the-task-state-when-the-database-is-lost.patch`
and its 2026.2 twin keep a server usable after an operation failed on
nova-compute during a database outage. nova-api sets a task state such as
`powering-on` before it hands an operation to nova-compute, and upstream's
`reverts_task_state` decorator clears it once the operation has failed. That
revert is a single write through nova-conductor. In an outage it fails like
the operation, and the server keeps the task state until nova-compute
restarts, because `_sync_power_states` skips an instance with a pending task.
Until then nova-api answers a start, a volume detach and an interface attach
of the server with a 409. The patch runs the revert through
`compute_utils.call_with_db_retries` from patch 0003, so it waits out a lost
database for up to 254 seconds, with no wait longer than 16 seconds, and
passes every other error on at the first attempt. Seven methods keep the
single revert, named in `_REVERTS_TASK_STATE_ONCE`: the six RPC calls among
the wrapped methods, whose caller waits for the answer, and
`terminate_instance`, whose retried ERROR write from patch 0003 already clears
its task state. The other 26 wrapped methods retry, among them the start, the
stop and the build. The nightly random chaos run 42752982735 found the defect
(issue #1652): dizzy started a server one second before `mariadb-pod-kill`,
both the start and its revert failed, and nova-api refused 245 actions on
that server with a 409 in the quiet tail after the last recovery.
The patch adds
`test_start_instance_reverts_task_state_after_lost_database`,
`test_start_instance_revert_gives_up_after_lost_database`,
`test_reverts_task_state_once_for_the_named_methods` and
`test_reverts_task_state_once_names_methods_of_the_manager`.
`test_reverts_task_state_instance_not_found`, `test_state_revert` and the
terminate tests of patch 0003 pass unchanged, and `verify_nova.sh` drives a
failed start through a lost database in the built image. Upstream status: not
yet proposed.

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (`gcc`, `cc`, `uv` and `python3-config` are not on `PATH`, and
  `/nix/store` holds no compiler, binutils or uv package)
- Virtualenv at `/var/lib/openstack` with all Nova dependencies
- The eleven console scripts and `nova-amqp-ready` available via `PATH`
- No WSGI entry script; the two APIs are launched via the
  `nova.wsgi.osapi_compute:application` and `nova.wsgi.metadata:application`
  module paths
- `openssl` on `PATH`, which nova-api runs to create an x509 keypair
- The noVNC console assets under `/usr/share/novnc`
- `sudo` present with no sudoers entry

**Unit tests:** nova ships a `.stestr.conf`, so `nix/lib/service-tests.nix`
runs its suite under stestr. It sets
`OS_NOVA_DISABLE_EVENTLET_PATCHING=False` for every service, the value nova's
tox py3 env uses: at 33.0.0 `nova/cmd/scheduler.py` selects the threading
backend at import while `nova/tests/unit/__init__.py` has already selected
eventlet, and oslo.service raises `BackendAlreadySelected` during stestr
discovery, before any exclude list applies. The other services ignore the
variable. Both releases carry an exclude file that excludes nothing. The first
runs counted 16,803 tests at 33.0.0, with 63 skips and 2 expected failures, and
16,613 at 34.0.0 with 67 skips and 2 expected failures; none hit an
environment-dependent failure.

**Image contract check:** `tests/container-images/verify_nova.sh` is the hard
gate. Its 16 tests cover `nova-manage --version` and `nova-status --help`, the
importability of `nova` and of `nova.virt.fake`, `os_vif`, `os_brick`,
`websockify`, `oslo_privsep` and `oslo_limit`, together with the
`ModuleNotFoundError` an `import libvirt` has to raise. Then come the three
package data files, the eleven console scripts as executables, and `--help` on
`nova-scheduler`, `nova-conductor`, `nova-novncproxy` and `nova-compute`. The
noVNC test asserts that the copied files are present and readable by the
service user and that the `package.json` version equals the `version` it
reads out of `images/nova/novnc.json`; with that version edited to `v9.9.9` it
is the only test that fails, reporting `1.7.0` against `9.9.9`.
The probe test covers its presence and executability, the exit 1 that names
port 5672 in a bare container, that it honours `NOVA_AMQP_PORT=1`, that a
`NOVA_AMQP_PORT` carrying a transport URL and one carrying `0` are both
refused without a traceback, the exit 0 against a connection the container
itself holds and past a descriptor that vanished mid-scan, that a connection
to 5671 counts with `NOVA_AMQP_PORT=5671` and one to 5672 does not, and the
exit 1 against the same connection seen from a second container joined to its
network namespace, with and without a shared PID namespace, once that
container has been shown the connection's row. The connection is held against
a listener that never accepts, so the container owns the client end alone and
a probe that read a row's local port would fail the ready checks.
`uwsgi --version`, uwsgi importing `nova`, the absence of `qemu-img`,
`sudo --version` and a refused
`sudo -n true` prove the runtime setup. The remaining tests check non-root
execution, the absence of build tools, the two state directories, empty
and owned by 42424 along with their parent, and an x509 keypair: the test
calls `generate_winrm_x509_cert` from `nova/crypto.py`, which runs
`openssl req` and `openssl pkcs12` the way nova-api does for
`POST /os-keypairs` with `"type": "x509"`, and expects a PEM certificate.
The last test checks that `[cache] socket_timeout` bounds the pymemcache client
of the [library patch](#service-images).
The WSGI check inspects the two modules instead of importing them: an import
runs `wsgi_app.init_application` at module level and dies with
`ConfigFilesNotFoundError` in a bare image. So it pairs
`importlib.util.find_spec` for each module path with an `ast.parse` of the
module source, and rejects a module whose only module-level binding of
`application` is the `None` sentinel.
Both release images pass all 63 assertions.
Pointed at a cinder image the script exits 1 with 40 of them failing. The 23
that pass are the non-root, build-tool, uwsgi and sudo checks, the absence of
libvirt, the non-empty output of `nova-manage` and `nova-status` (an error
message there), six assertions of the probe test that hold without the
probe, and the pymemcache bound, which the cinder image carries too.

**Build and verify:**

```bash
nix build .#nova-2026_1-image && ./result | docker load
bash tests/container-images/verify_nova.sh nova:2026.1
```

### nova-compute

**Location:** `images/nova-compute/image.nix` and
`images/nova-compute/sudoers`, built from the lock `nix/locks/<release>/nova/`
with its `nova-compute` dependency group

nova-compute runs from this image on a compute cluster's hypervisor nodes. It
is built from nova's own lock (33.0.0 for 2026.1, 34.0.0 for 2026.2), so
`nova-compute:2026.1` and `nova:2026.1` carry the same nova with the same
patches and constraints, and it is published under the same four tags as
`ghcr.io/c5c3/nova` (see
[Tag Schema](./build-images-workflow.md#tag-schema)). On top of nova the image
carries the libvirt binding, `qemu-img`, the host tools for iSCSI, multipath
and NVMe that os-brick (the library nova attaches volumes with) runs,
`mount.nfs` for the NFS exports nova mounts itself, `cryptsetup`,
`genisoimage`, the Ceph client, and a rootwrap and sudo posture that lets the
unprivileged `openstack` user start nova's privileged helpers.
The [nova](#nova) control-plane image carries none of it (decision D14 of
issue #1014). Its consumer is the [NovaCompute](../nova/novacompute-crd.md)
node pool, which runs it under the tag of the Nova's installed release.

The image has a directory of its own instead of being part of
`images/nova/image.nix`. `hack/ci-generate-cleanup-matrix.sh` turns every
`images/<name>/` directory into a package the nightly GHCR cleanup prunes. The only
other packages it knows are the `<name>-operator` images, one per `operators/<name>/`
directory with a `go.mod`. And `verify_nova.sh` would share an image definition with
an image it must not describe.

`image.nix` builds the image on `nix/lib/service-image.nix` under the name
`nova-compute`, with the venv `env.venvWith [ "nova-compute" ]`: nova's default
dependencies plus the `nova-compute` group, which `hack/nix-lock.sh` writes
from the `nova-compute` block of `extra-packages.yaml` (`libvirt-python` at
both releases). `upper-constraints.txt` fixes the binding's version: 12.0.0 at
2026.1, 12.6.0 at 2026.2. PyPI ships it as an
sdist only, and `nix/lib/python-env.nix` builds it against the libvirt of
`nix/pkgs/libvirt.nix`, the derivation the [libvirt](#libvirt) image runs
(`checks.<system>.libvirt-pairing` holds the two together). The nova image's
venv and nova's unit-test venv stay without it.

There is no noVNC tree and no `nova-amqp-ready`: the NovaCompute pod runs no
probe, because the service state Nova reports is its health signal.

**Runtime packages** (the `packages` of `image.nix`, the same list in both
releases):

| Package | What runs it |
| --- | --- |
| `qemu-utils` | `qemu-img create` (`nova/virt/libvirt/utils.py`), `qemu-img info` and `convert` (`nova/privsep/qemu.py`), and `qemu-nbd` |
| `openiscsi` | `iscsiadm` (`os_brick/initiator/connectors/iscsi.py`) and `iscsid`; a root link puts `iscsiadm` at `/sbin/iscsiadm`, which os-brick reads at import |
| `multipath-tools` | `multipath`, `multipathd` and `kpartx` (`os_brick/initiator/linuxscsi.py`) |
| `nvme-cli` | `nvme` (`os_brick/initiator/connectors/nvmeof.py`, `os_brick/privileged/nvmeof.py`) |
| `lsscsi` | `lsscsi` (`os_brick/initiator/linuxscsi.py`) |
| `nfs-utils` | `mount.nfs`, the helper `mount -t nfs` runs, and `rpc.statd`. nova mounts a Cinder NFS export itself, without os-brick: `LibvirtNFSVolumeDriver` (`nova/virt/libvirt/volume/nfs.py`) goes through `nova/virt/libvirt/volume/mount.py` to `mount` in `nova/privsep/fs.py`, below `[libvirt] nfs_mount_point_base` (default `$state_path/mnt`). nixpkgs installs the helpers into `bin/`; root links put them at `/sbin`, where util-linux looks for `mount.<type>`, and `mount.nfs` also at `/usr/sbin`, noble's path |
| `cryptsetup.bin` | `cryptsetup` (`os_brick/encryptors/luks.py`) for encrypted volumes; the compute contract renders `[key_manager] backend = barbican` when Barbican is enabled |
| `cdrkit` | `genisoimage`, the default of `[DEFAULT] mkisofs_cmd` (`nova/conf/configdrive.py`), which builds config drives |
| `ceph-client` | `ceph` and `rbd` (`nova/storage/rbd_utils.py`): `ceph mon dump` in `get_mon_addrs`, `rbd import` in `import_image`, `rbd export` in `export_image` and `ceph df` in `get_pool_info` |
| `util-linux.bin`, `e2fsprogs.bin`, `kmod`, `sg3_utils`, `lvm2.bin` | The tools noble's package closure carried that nova's privsep and os-brick run by name: `mount`, `umount`, `blockdev`, `findmnt`, `lsblk`, `blkid`, `losetup`, `mkswap`, `mkfs`, `nsenter`, `mkfs.ext4`, `e2fsck`, `resize2fs`, `modprobe` (with xz and zstd), `sg_scan` and `dmsetup` |
| `rados`, `rbd` | The modules of `nix/pkgs/ceph-bindings.nix`. `nova/storage/rbd_utils.py` imports them behind a guard, and `RBDDriver.__init__` raises `RuntimeError('rbd python libraries not found')` through `_check_for_import_failure` without them |

Two more root links come from nixpkgs' systemd without adding it to `PATH`:
`/lib/udev/scsi_id` (`get_scsi_wwn` in `os_brick/initiator/linuxscsi.py`) and
`/usr/bin/udevadm`. nixpkgs' `udev` ships no binaries, and the full systemd on
`PATH` would bring `reboot`, `halt` and `init`. Measured with
`nix path-info -S` on `x86_64-linux`, the store paths of the 2026.1 image hold
about 3.06 GB against 0.57 GB for the nova image; Ceph, systemd, libvirt and
QEMU's tools make most of the difference.

**Node identities:** nixpkgs' packages run no postinst, but `openiscsi`
installs an `/etc/iscsi/initiatorname.iscsi` it generated at build time.
os-brick reports the initiator name and the host NQN to Cinder as the node's
identity, so a baked file would give every compute node the same IQN or NQN,
and a baked `/etc/multipath.conf` can disagree with the host's `multipathd`.
The image removes `/etc/iscsi/initiatorname.iscsi`, `/etc/nvme/hostnqn`,
`/etc/nvme/hostid` and `/etc/multipath.conf`, and `iscsiadm --version` and
`nvme version` still run without them.

**Ceph client:** the image writes the `ceph-bindings.pth` of the
[glance](#glance) section. The client is Ceph 20.2.4 (Tentacle) from
`nixpkgs-images`, as in the [cinder](#cinder) image, and the image creates no
`ceph` system user. The
NovaCompute still offers no `imagesType: rbd`, because it carries no Ceph
credential contract (see the [NovaCompute reference](../nova/novacompute-crd.md)).

**Rootwrap and sudo posture:** nova's root helper is
`sudo nova-rootwrap <[DEFAULT] rootwrap_config>`, and `rootwrap_config`
defaults to `/etc/nova/rootwrap.conf`. nova-compute hands that helper to every
privsep context it starts: os-brick's, nova's `sys_admin_pctxt` and os-vif's.
A privsep context is a root daemon oslo.privsep starts through
`privsep-helper`, and the helper is how it gets root.
The compute contract renders no `[privsep*]`, `[workarounds]` or
`rootwrap_config` key, so nova's default helper is the one that runs. The
`rootwrap.conf` nova installs points `filters_path` and `exec_dirs` at system
directories, where neither `compute.filters` nor `privsep-helper` lives, and
the programs of this image live in `/nix/store`. The image closes both gaps:

- `/etc/nova/rootwrap.conf`, written by `nix/lib/rootwrap-conf.nix`, sets
  `filters_path=/var/lib/openstack/etc/nova/rootwrap.d` and
  `exec_dirs=/var/lib/openstack/bin,` followed by the store `bin` directory of
  every runtime package. The file is root-owned with mode 0644. It records
  where this image keeps its binaries, which is image plumbing, so the
  config-free rule of the nova image does not cover it
- `/etc/sudoers.d/nova-compute`, mode 0440, sets a global `secure_path` that
  starts with `/var/lib/openstack/bin` and holds one rule:
  `openstack ALL = (root) NOPASSWD: /var/lib/openstack/bin/nova-rootwrap /etc/nova/rootwrap.conf *`.
  `visudo -csf` checks it at build time. The strict flag makes a reference to
  an undefined alias fatal, such as a `NOPASSWD` that lost its colon and reads
  as an alias name; plain `visudo -c` only warns about it

oslo.rootwrap always admits `privsep-helper` run as root, whatever the filters
say, so one rule covers every privsep daemon nova-compute starts, and
`sudo -n true` stays refused. Through `privsep-helper` the rule is
root-equivalent, which is what nova's own design grants its service user. The
pod that runs this image is privileged on a hypervisor node anyway. Because
`secure_path` is global, a consumer that runs nova-compute as root resolves the
same helper. sudo runs the PAM stack of `nix/lib/service-image.nix`, whose
account phase permits: the image has no `/etc/shadow`, and the one rule names
a `nologin` service user with no password ageing to check.

**Open vSwitch client:** os-vif plugs OVS ports through
`[os_vif_ovs] ovsdb_interface`, whose default `native` is the ovsdbapp IDL.
ovsdbapp is a Python library already in the virtualenv (2.16.1 at 2026.1,
2.19.0 at 2026.2), and nova runs no `ovs-*` binary itself. The image therefore
installs no OVS package. Pointing
`[os_vif_ovs] ovsdb_connection` at the host's OVSDB socket is the consumer's
configuration.

**What the image expects from its pod** (the
[NovaCompute node contract](../nova/novacompute-crd.md#node-contract) is the pod
spec that meets it):

- Configuration mounted below `/etc/nova`, such as `/etc/nova/compute.conf.d`,
  and never a volume at `/etc/nova` itself, which would hide `rootwrap.conf`
- Privilege escalation allowed (`allowPrivilegeEscalation` not `false`), since
  `sudo` is a setuid binary
- The host's `/etc/iscsi`, `/etc/nvme` and `/etc/multipath*` mounted, so
  os-brick reports the node's own identity and agrees with the host's
  `multipathd`
- `/var/lib/nova` mounted from the host (a `hostPath`, never an `emptyDir`):
  it holds `compute_id`, the node identity nova-compute writes on first start
  and must find again after every pod recreation, and `instances` below it.
  Without it the next start writes a new node UUID, which collides with the
  existing `ComputeNode` record of the host
- For a consumer that runs nova-compute as the image's `openstack` user:
  `/var/lib/nova`, `/var/lib/nova/instances` and `/var/lib/nova/tmp` on the
  host owned by 42424:42424 before nova-compute starts. The NovaCompute pod
  runs nova-compute as root, because a stock host's libvirt socket is
  `root:libvirt` 0660 with a host-specific group ID, so it needs no ownership
  change. It creates `instances` itself, `root:root` 0755, in its
  `create-instances-dir` init container (see the
  [node contract](../nova/novacompute-crd.md#node-contract)). A non-root
  consumer needs the owner change. The mount hides the
  image's own directories, the kubelet creates a missing `hostPath` directory
  as `root:root` 0755, and `fsGroup` does not apply to a `hostPath`. On a
  directory nova-compute cannot write, the first start fails to write
  `compute_id` and exits with `InvalidNodeConfiguration`. An init container
  running as root sets the owner with
  `install -d -o 42424 -g 42424 /var/lib/nova /var/lib/nova/instances /var/lib/nova/tmp`,
  which leaves everything below the three directories alone. Never
  `chown -R`: the instance disks below `instances` belong to libvirt and QEMU
- `[DEFAULT] state_path = /var/lib/nova` in the compute configuration, so
  Nova writes `compute_id` to the mounted path, overriding the default
  `$pybasedir` location

**Final image properties:**

- Runs as `openstack` user (UID 42424, GID 42424)
- Contains no build tools (no `gcc`, `cc`, `uv`, `python3-config` or
  `pkg-config` on `PATH`, and no compiler, binutils or uv package in
  `/nix/store`)
- Virtualenv at `/var/lib/openstack` with Nova, its dependencies and
  `libvirt-python`
- `sudo` present with the one `nova-rootwrap` rule

**Image contract check:** `tests/container-images/verify_nova_compute.sh` runs
inline on pull requests and in `verify-nova-compute-image` on push. Its
eleven tests, of which test 10 runs right after test 4:

1. `nova-compute`, `nova-manage`, `nova-rootwrap` and `privsep-helper` are
   executable, and `nova-compute --help` exits 0.
2. `import libvirt` succeeds, `libvirt.getVersion()` is at least `12000000`,
   since the binding links the libvirt the libvirt image runs, and the
   installed `libvirt-python` equals the effective pin of the image's
   release. The release is `NOVA_COMPUTE_RELEASE`, which both CI jobs set
   from `matrix.release`; unset, it is the one whose `source-refs.yaml` names
   the image's nova, which needs a tag pin. The pin comes from
   `overrides/<release>/constraints.txt` when that file carries one and from
   `upper-constraints.txt` otherwise, the order `hack/nix-lock.sh` merges
   them in. A nova version that no release or more than one release carries,
   a `-libvirt-python` override and a missing pin each fail with a message
   naming the value.
3. `nova.virt.libvirt.driver`, the os-brick iSCSI and NVMe connectors, the
   LUKS encryptor and `vif_plug_ovs.ovsdb.impl_idl` import.
4. The eleven host tools run, `ceph --version` and `rbd --version` among
   them, one assertion per tool, so a missing package names itself.
5. The four identity files are absent.
6. The posture holds: the two `rootwrap.conf` lines, `compute.filters`, six
   trusted paths that the service user cannot write, one `NOPASSWD` entry in
   `sudo -n -l` and a refused `sudo -n true`.
   `sudo -n nova-rootwrap /etc/nova/rootwrap.conf id` exits 99 with
   `Unauthorized command: id`, as the service user and as root.
   `privsep-helper` run through rootwrap exits 1 with
   `ConfigFilesNotFoundError`, which proves rootwrap found it through
   `exec_dirs` (without that entry rootwrap exits 96 with
   `Executable not found`).
7. The container runs as `openstack`.
8. The build-tools check of `tests/lib/build_tools.sh` passes, and
   `pkg-config` is not on `PATH`.
9. The state directories match `verify_nova.sh` test 13.
10. The bindings checks of the [glance](#glance) Test 13 pass.
    `nova.storage.rbd_utils.rbd` and `nova.storage.rbd_utils.rados`, the
    attributes `RBDDriver.__init__` checks, are not `None`. `rbd help export`
    and `rbd help import` exit 0, and the
    `ceph --version` line starts with `ceph version `; the script logs that
    line and asserts no version.
11. The tools nova and os-brick run as root resolve: one `command -v` probe
    per tool of the noble closure, `/sbin/mount.nfs`, `/sbin/iscsiadm` and
    `/lib/udev/scsi_id` are executable, and `modprobe --version` lists
    `+ZSTD` and `+XZ`, so the host's compressed modules load.

The 2026.1 and 2026.2 images pass all 90 assertions. Pointed at the nova
control-plane image, the script exits 1: test 2 reports
`ModuleNotFoundError: No module named 'libvirt'`, and tests 4, 6, 10 and 11 fail
on the missing tools, posture and bindings.

## Release-independent images

These images ship software from outside the OpenStack release matrix. They have
no key in `releases/*/source-refs.yaml` and no lock under `nix/locks/`, and are
built once per upstream version instead of once per release.

### ovn

**Location:** `images/ovn/source.json` (the pin), `images/ovn/ovn.nix` (the
build), `images/ovn/image.nix` (the image)

OVN and Open vSwitch daemons and client tools, compiled by Nix from pinned
upstream commits and shipped on the FHS façade of `nix/lib/fhs-layout.nix`
([Nix Image Build](./nix-image-build.md#source-built-images)).

| Property | Value |
| --- | --- |
| Base image | none; the root flake builds the image from `nixpkgs-images` |
| Version pin | `"version": "v26.03.2"` in `images/ovn/source.json`, content-pinned by `rev` and `hash` |
| Open vSwitch | The commit the `ovs` submodule gitlink names at that OVN commit, `ovs.rev` with `ovs.hash` |
| User | `openstack` (UID 42424, GID 42424), the `fakeNss` entry of the façade |
| Entrypoint | None; every workload names the daemon it runs |

**Build (`images/ovn/ovn.nix`):**

- Fetches OVN at `rev` and OVS at `ovs.rev` with `fetchFromGitHub`, each by
  commit and NAR hash, and puts the OVS tree where the empty submodule
  directory was
- Builds with the requirements of OVN's
  `Documentation/intro/install/general.rst`: `autoconf`, `automake`,
  `libtool`, `pkg-config`, OpenSSL, unbound and `libcap_ng`, plus the
  `python3` the OVS code generation needs
- Builds OVS, then OVN against the OVS source tree
  (`--with-ovs-source`). Both configure with
  `--prefix=$out --localstatedir=/var --sysconfdir=/etc`
- Drops the headers, the static libraries, the man pages, `$out/etc`, the OVS
  Python package, the bugtool plugins and every script whose first line names
  python3; `disallowedRequisites` keeps python3 out of the closure
- Fails in its `installCheckPhase` when `ovn-northd --version` names another
  version than the pin

**Image (`images/ovn/image.nix`):**

- The façade with `/usr/share/ovn` and `/usr/share/openvswitch` linked into
  the store path of the build, the build itself, and the packages listed below
- `/var/run` links to `/run`. `/run/openvswitch`, `/run/ovn`,
  `/var/lib/openvswitch`, `/var/lib/ovn`, `/var/log/openvswitch`,
  `/var/log/ovn`, `/etc/openvswitch` and `/etc/ovn` exist, all owned by 42424
- The OCI labels title `ovn`, description "OVN and Open vSwitch daemons and
  client tools built from pinned upstream sources", licenses `Apache-2.0`,
  vendor `SAP SE` and version `26.03.2`; `User` `42424:42424`

**Installed paths:**

| Path | Contents |
| --- | --- |
| `/bin` | `ovn-northd`, `ovn-controller`, `ovn-nbctl`, `ovn-sbctl`, `ovn-appctl`, `ovsdb-tool`, `ovsdb-client`, `ovsdb-server`, `ovs-vswitchd`, `ovs-vsctl`, `ovs-appctl`, `ovs-ofctl`, and the commands of the packages below |
| `/usr/share/ovn` | OVN's OVSDB schemas and `scripts/ovn-ctl`, a link into the store |
| `/usr/share/openvswitch` | The OVS OVSDB schemas and `scripts/ovs-ctl`, a link into the store |

**Runtime packages (nixpkgs):**

| Package | Purpose |
| --- | --- |
| `coreutils`, `findutils`, `gnugrep`, `gnused`, `gawk` | The commands `ovn-ctl`, `ovs-ctl` and the operator's scripts run (`id`, `install`, `date`, `seq`, `find`, `grep`, `sed`, `awk`) |
| `hostname` | `hostname -f`, which the database reconciler runs |
| `iproute2` | `ip`, which the chassis DaemonSets of issue #903 use to inspect interfaces |
| `iputils` | `ping`, which the OVN datapath e2e probes send across the Geneve tunnel; they run as root, since a store path carries no file capability |
| `kmod` | `modprobe`, which those DaemonSets use to load host kernel modules from the `/lib/modules` they mount |
| `glibc` | `ldd`, which `verify_ovn.sh` runs on the daemons |

OpenSSL, unbound and `libcap_ng` are in the image as the libraries the
daemons link against.

**Version output:** OVN programs print `<prog> 26.03.2` on `--version`,
followed by `Open vSwitch Library 3.7.0`, the OVS revision they were built
against. OVS programs print `<prog> (Open vSwitch) 3.7.0`. Those two numbers
agreeing is what the single pin buys, and
`tests/container-images/verify_ovn.sh` compares them.

**Non-root by default:** `ovsdb-server`, `ovn-northd` and the client tools need
no privileges, so the image runs as `openstack`. The chassis pods of issue #903
set `runAsUser: 0` and the capabilities they need in their own pod spec.

**Version pin:** Open vSwitch has no version of its own to choose. It follows
the `ovs` submodule gitlink (decision D1 of issue #898): one version line to
bump, one Renovate rule. OVN's `Documentation/intro/install/general.rst` notes
under Build Requirements that the submodule is "not recommended to be used as a
source for OVS build"; ovn-kubernetes builds its OVS from that gitlink in
`dist/images/Dockerfile.fedora`, and this image does the same.

`version` names a git tag, which is a mutable ref: upstream can move or delete
it. The build therefore never resolves the tag. It fetches `rev`, the commit
the tag names, and `ovs.rev`, the commit the `ovs` gitlink names at `rev`,
each by its NAR hash. `make nix-lock` reads the gitlink out of a shallow,
blobless fetch of `rev` and writes `ovs.rev` and both hashes, and the
`nix-lock-check` job fails while the committed pin differs from what it
writes. Neither a moved OVN tag nor a changed gitlink can alter the image
without a change in this repository, and a `rev` that does not build the
tagged version fails the build's version guard.

A Renovate `customManager` tracks `ovn-org/ovn` github-tags on the `version`
and `rev` keys of `images/ovn/source.json`, so a tag pull request moves both.
Major and minor bumps are disabled to hold the image on the 26.03 LTS line,
and digest updates are disabled too. Patch bumps wait a three-day cooldown and
are **not** automerged: the pull request fails `nix-lock-check` until someone
runs `make nix-lock` on its branch, which writes the hashes and the OVS
commit. See [Dependency Management](../../contributing/dependency-management.md).

**Image contract check:** `tests/container-images/verify_ovn.sh` runs nine
tests against a built image. Five cover the software: the pinned OVN version on
`ovn-northd`, `ovn-controller`, `ovn-nbctl` and `ovn-sbctl`, the OVS daemons
and clients, the shipped OVS matching the revision OVN links against,
`ovn-ctl` and `ovs-ctl` running under the image's shell, and `ovsdb-tool
create` building a database from each of `ovn-nb.ovsschema`, `ovn-sb.ovsschema`
and `vswitch.ovsschema` — the schemas are the runtime artifact this image
exists to serve, and no other assertion here reads them. The other four cover
the packaging: `ldd` free of unresolved libraries with `libssl.so.3` linked
into the TLS-speaking daemons, no build toolchain and no development headers
(`assert_no_build_tools` of `tests/lib/build_tools.sh` lists the store too),
UID 42424 with writable state directories, and `modprobe`, `ip`, `ping`,
`hostname` and `find` on `PATH`, with `hostname -f` exiting 0.

### keystone-federation-proxy

**Location:** `images/keystone-federation-proxy/source.json` (the pin),
`images/keystone-federation-proxy/mod_auth_openidc.nix` (the module build),
`images/keystone-federation-proxy/httpd-base.conf` (the Apache scaffold),
`images/keystone-federation-proxy/image.nix` (the image)

The Apache reverse proxy that terminates OIDC and SAML in front of Keystone,
built by Nix. The keystone operator projects it into the Keystone API pod when
an OIDC or SAML `KeystoneIdentityBackend` is attached.

- mod_auth_openidc is compiled from the upstream commit `source.json` pins,
  with Redis support through hiredis and without brotli and jq, and upstream's
  `make check` runs in the build.
- Apache and mod_auth_mellon come from the `nixpkgs-images` revision
  `flake.lock` pins.
- Both modules are built with their `modules/` directory stripped, and a
  closure guard fails the build when the debug references to httpd's `dev`
  output or gcc come back.

The image is the FHS façade of `nix/lib/fhs-layout.nix` without a Python
environment, plus `coreutils`. `/usr/sbin/apache2` is nixpkgs' `httpd`, the
command the operator runs, and `/etc/keystone-federation-proxy/httpd-base.conf`
loads the modules by their store paths, `mod_unixd` and `mod_log_config`
included. `/etc/keystone-federation-proxy/` with its `conf.d/` and `metadata/`
mount points, `/var/www/html` and `/tmp` (mode 1777) are real directories. The
image runs as UID 42424 and sets no `Cmd` and no `Entrypoint`; the operator
renders the `apache2 -DFOREGROUND` command, and the scaffold listens on port
5050.

The move from the Docker image changed three versions:

| Component | Docker image (Ubuntu noble) | Nix image |
| --- | --- | --- |
| Apache httpd | 2.4.58 | 2.4.69 |
| mod_auth_mellon | 0.19.0 | 0.19.1 |
| mod_auth_openidc | 2.4.15.1 | 2.4.20.3 |

mod_auth_openidc 2.4.20 stretches `OIDCCryptoPassphrase` with PBKDF2, so the
session and state cookies the Docker image issued fail to decrypt once on the
Nix image. A browser in the middle of a login or with a websso session logs in
again once; bearer-token CLI authentication is unaffected. A backend with
OAuth 2.0 introspection logs upstream's startup warning that the OAuth 2.0
Resource Server functionality is deprecated in favour of mod_oauth2. A
ControlPlane on the default `ghcr.io/c5c3/keystone-federation-proxy:latest`
picks the image up on the next pod start.

```bash
nix build .#keystone-federation-proxy-image
./result | docker load

# Run the full image contract check
bash tests/container-images/verify_keystone_federation_proxy.sh keystone-federation-proxy:latest
```

[Nix Image Build](./nix-image-build.md#source-built-images) describes the
module build and its guards. The build, verification and tag scheme are
described in
[build-keystone-federation-proxy / merge-keystone-federation-proxy-image](./build-images-workflow.md#build-keystone-federation-proxy-merge-keystone-federation-proxy-image).

### backup-shifter

**Location:** `images/backup-shifter/image.nix`

The rclone shifter for the OVN database backups, built by Nix: the FHS façade
of `nix/lib/fhs-layout.nix` without a Python environment, plus `rclone` and
`coreutils`. It is the `shifter` container of the `OVNCentral` backup CronJob
and runs only when `spec.backup.s3` is set, copying the northbound and
southbound snapshots the `backup` init container left on the PVC to the
configured bucket. rclone comes from the `nixpkgs-images` revision `flake.lock`
pins, so the image has no version pin of its own. The image sets no `Cmd` and
no `Entrypoint`: the operator renders the `rclone copy` command and the
`RCLONE_S3_*` environment onto the CronJob container.

```bash
nix build .#backup-shifter-image
./result | docker load

# Run the full image contract check
bash tests/container-images/verify_backup_shifter.sh backup-shifter:latest
```

[Nix Image Build](./nix-image-build.md) describes the flake, the shared library
and the local commands. The build, verification and tag scheme are described in
[build-backup-shifter / merge-backup-shifter-image](./build-images-workflow.md#build-backup-shifter-merge-backup-shifter-image).

### libvirt

**Location:** `images/libvirt/image.nix` and `images/libvirt/qemu.nix`, with
the libvirt of `nix/pkgs/libvirt.nix`

The libvirt daemon and QEMU for hypervisor nodes whose host image has neither,
built by the root flake as `libvirt-image`
([Hypervisor images](./nix-image-build.md#hypervisor-images)). libvirt and
QEMU come from the `nixpkgs-images` revision `flake.lock` pins, so the image
has no release axis, and a re-lock moves both: libvirt 12.2.0 and QEMU 10.2.4
at the current pin. The Docker image the lab ran before #1407 carried noble's
libvirt 10.0.0 and QEMU 8.2.2. The hypervisor package of issue #1142 runs the
image privileged as a DaemonSet beside `nova-compute`. The `libvirt-e2e`
DaemonSet of the `e2e-nova-libvirt` CI job is its second consumer: it runs the
image on a kind node, where QEMU emulates the guest without KVM.

| Content | Why it is in the image |
| --- | --- |
| `nix/pkgs/libvirt.nix` | `libvirtd`, `virtlogd`, `virsh` and `virt-admin`, each linked into `/bin`. Built with `--sysconfdir=/etc`, so libvirtd reads `/etc/libvirt/libvirtd.conf` and `/etc/libvirt/qemu.conf`, keeps its secrets below `/etc/libvirt/secrets` and finds its TLS files below `/etc/pki`. nixpkgs' wrapper puts `dnsmasq`, `iptables`, `nftables`, `lvm2` and the other helpers libvirt runs on the daemon's `PATH` |
| `images/libvirt/qemu.nix` | `qemu-system-x86_64`, also at `/usr/bin/qemu-system-x86_64`, and `qemu-img`. The `x86_64-softmmu` target alone, with the rbd block driver for a Cinder volume on Ceph; built without libiscsi and curl, and without the GTK, SDL, OpenGL, PulseAudio, PipeWire, JACK, SPICE and smartcard parts noble kept in Recommends |
| `dmidecode` | libvirt reads the host's SMBIOS (firmware system information) data with it |
| `iproute2` | `ip` |
| `kmod` | `modprobe` and `rmmod`, for the `vhost_net` and NFS client modules of the host's module tree; nixpkgs builds kmod with xz and zstd and searches `/lib/modules` last |
| `systemd` | `/usr/bin/systemctl` and `/usr/bin/systemd-run`, the commands the lab's `libvirtd.sh` starts libvirtd with |
| `coreutils`, `findutils`, `gnugrep`, `gnused`, `gawk`, `getent` | the commands of the lab scripts (`sha256sum`, `comm`, `cut`, `sort`, `tr`, `awk`, `grep`) and of the contract check (`getent group`) |

QEMU is built without modules, so every block driver is compiled in, and the
choice is made at configure time: `qemu-img --help` lists `rbd` and none of
`curl`, `http`, `https`, `ftp`, `ftps`, `iscsi`, `nfs` or `ssh`. QEMU would
otherwise connect to a URL that a disk or a backing file names, from the
node's address. QEMU's NBD client is compiled in, so a disk or backing file
that names an NBD server still makes QEMU connect to it; Nova rejects a
downloaded Glance image that has a backing file. The rbd driver links the
librbd of Ceph 20.2.4 and adds `ceph.lib`, about 1 GB, to the closure; the
store paths of the image hold about 1.99 GB on `x86_64-linux`.

**Firmware:** the UEFI firmware is QEMU's own edk2 build.
`/usr/share/qemu` holds QEMU's `share/qemu`, where libvirt's `qemu_datadir`
looks for firmware descriptors, with copies of the descriptors that name
`/usr/share/qemu/<file>` instead of the store path: libvirt records the
descriptor's path in a UEFI guest's XML, and the next image has another store
path. `/usr/share/OVMF/OVMF_CODE_4M.fd` and `/usr/share/OVMF/OVMF_VARS_4M.fd`,
the names noble's ovmf package used, link to `edk2-x86_64-code.fd` and
`edk2-i386-vars.fd`.

**libvirt and nova-compute:** the [nova-compute](#nova-compute) image builds
`libvirt-python` against the same `nix/pkgs/libvirt.nix` derivation, so the
client and the daemon are one libvirt, and `checks.<system>.libvirt-pairing`
fails `nix flake check` when either side takes another one.
`tests/container-images/verify_libvirt.sh` checks that `libvirtd --version`
reports 12; the major moves with the `nixpkgs-images` pin. libvirtd prints the
name it was started by, and nixpkgs' wrapper starts it under the wrapper's
path, so the line reads `/sbin/libvirtd (libvirt) 12.2.0` when `PATH` finds it.

**What the image does not carry:** the image has no `Cmd` and no
`Entrypoint`. The consumer renders `libvirtd.conf`, `qemu.conf` and the start
command. `/etc/libvirt` is a writable copy of libvirt's default configuration,
`qemu.conf` with noble's mode 0600, and keeps the definition of the `default`
NAT network at `/etc/libvirt/qemu/networks/default.xml` without its autostart
link. The consumer runs libvirtd in the host's network namespace, where that
network would create `virbr0` and NAT rules on the node.

**Runs as root:** libvirtd has to run as root, so the image sets no `User`
and creates no `openstack` user (see [Design Deviations](#design-deviations)).
fakeNss writes the guest accounts noble's packages created, with noble's IDs:
the `libvirt-qemu` user (UID 64055, primary group `kvm`) and the `libvirt`
(103) and `kvm` (104) groups. nixpkgs compiles root as libvirt's default QEMU
user, and the lab and the e2e suite set `user = "root"` in `qemu.conf`. The
consumer sets the socket's ownership in its own configuration.

The same applies to `/dev/kvm`. A privileged container gets its own device
node with the host's group ID and mode. Debian and Ubuntu hosts create it as
`root:kvm` with mode `0660`, and their `kvm` group ID usually differs from the
image's, so QEMU cannot open the device and a guest with `virt_type=kvm` does
not start. Before it starts libvirtd, the consumer runs
`chown root:kvm /dev/kvm && chmod 0660 /dev/kvm` on the container's own device
node. On a hostPath mount of the host's `/dev` the same command would change
the host's device.

**Tags:** the image streams as `libvirt:latest`. CI publishes
`ghcr.io/c5c3/libvirt` as `<sha>`, and on `main` as `latest` and
`<libvirt-version>-r<N>`, such as `12.2.0-r57`, where `N` counts the commits
under `images/libvirt`, `nix/pkgs/libvirt.nix`, `nix/lib/image-defaults.nix`
and `flake.lock` (see the
[tag table](./build-images-workflow.md#release-independent-images)). Every
run of `build-images.yaml` on `main` that is not a pull request rebuilds the
image and moves `latest` to the new manifest. The keeper tag is created once
per value and never moved, so it stays on the first build that had it, and
[Retention](./build-images-workflow.md#retention) keeps every manifest that
carries one, the `<libvirt-package-version>-r<N>` tags of the Docker-built
image included. A manifest left with its `<sha>` tag alone is deleted once it
is older than 24 hours. A consumer therefore pins the keeper tag by digest, as
the lab does with `ghcr.io/c5c3/libvirt:<tag>@sha256:<digest>`.

```bash
nix build .#libvirt-image && ./result | docker load

# Run the full image contract check
bash tests/container-images/verify_libvirt.sh libvirt:latest
```

The contract check runs without `--privileged`. It checks the libvirt 12
version line, the QEMU and `qemu-img` versions, the tools on `PATH` and the
commands of the lab scripts (`modprobe --version` listing `+ZSTD` and `+XZ`
among them), the firmware files and the x86_64 descriptor, root, the guest
accounts, the network definition without its autostart link, and the absence
of build tools, `git` and `python3`. Its daemon smoke test names a log file
in `/etc/libvirt/libvirtd.conf`, starts `libvirtd` in the container, waits at
most 30 seconds for `/run/libvirt/libvirt-sock`, and asks the QEMU driver for
its version and its x86_64 domain capabilities: the emulator path, the `efi`
firmware value, and a written log file, which proves that libvirtd reads
`/etc/libvirt`. Its rbd test reads the driver list of `qemu-img --help` and
runs `qemu-img info rbd:volumes/x`: librados runs and fails with
`error connecting`, because no `ceph.conf` names a monitor. Its secret test
makes the calls of the lab's `ceph-secret.sh`
([Lab hypervisors](../infrastructure/infrastructure-manifests.md#lab-hypervisors))
against `libvirtd`: it defines a private, ephemeral `ceph` secret, sets its
value with `virsh secret-set-value --file` from a base64 key with a trailing
newline, and checks that `secret-get-value` refuses it, that a second secret
with its private flag disabled reads the key back unchanged, and that
`/etc/libvirt/secrets` stays empty.

Its build, verification and tag scheme are described in
[build-libvirt / merge-libvirt-image](./build-images-workflow.md#build-libvirt-merge-libvirt-image).

### openstack-hypervisor-operator

**Location:** `images/openstack-hypervisor-operator/source.json` (the pin),
`manager.nix` and `patch-checks.sh` (the build), `image.nix` (the image)

openstack-hypervisor-operator (hvo) from `cobaltcore-dev`, compiled by Nix from
a pinned commit of its upstream `main` branch with the patches under
`images/openstack-hypervisor-operator/patches/` applied. The hypervisor package
of issue #1142 deploys it with the upstream Helm chart of the same commit:
`deploy/overlays/metal-stack/hypervisor/hvo-release.yaml` runs it on the
metal-stack lab (see
[Lab hypervisors](../infrastructure/infrastructure-manifests.md#lab-hypervisors)).

| Property | Value |
| --- | --- |
| Build | `buildGo127Module` of `nixpkgs-images` ([Nix Image Build](./nix-image-build.md#source-built-images)) |
| Runtime base | none; `nix/lib/static-image.nix`, the stand-in for `gcr.io/distroless/static:nonroot` |
| Version pin | `rev` in `images/openstack-hypervisor-operator/source.json`, a 40-character commit of upstream `main` (`hack/ci-resolve-hvo-commit.sh` prints it), with `hash` and `vendorHash` |
| User | `65532:65532`, the `nonroot` user of the distroless base |
| Entrypoint | `/usr/bin/manager` |
| Label | `io.c5c3.upstream-commit`, set to the pinned commit |

**Build (`manager.nix`):**

- Fetches the pinned commit of
  `https://github.com/cobaltcore-dev/openstack-hypervisor-operator` by commit
  and NAR hash, so no branch or tag decides what is compiled, and downloads
  the Go modules into a fixed-output derivation checked against `vendorHash`
- Applies every `*.patch` under `patches/`, in name order, to the module
  download and the build alike. A patch that does not apply fails the patch
  phase
- Runs `patch-checks.sh` in its `checkPhase`, in the patched tree with the
  vendored modules. `check_live_migrate_opts` fails when Go code outside the
  tests and outside `vendor/` still names gophercloud's
  `servers.LiveMigrateOpts`, whose `BlockMigration` cannot carry `"auto"`.
  The grep matches the bare type name, so a literal, a `var`, `new()`, a
  pointer and an aliased import all fail. Only a `//` outside a double-quoted
  string before the name lets the line pass, so a comment passes while a `/`
  in a string or a division does not. That catches a live migration a pin
  move adds or reshapes, and a re-cut patch that lost its `controller.go`
  hunk; a grep error fails the build too
- Runs `TestLiveMigrateAutoBody`, the test patch 0001 brings, and fails unless
  the log shows `--- PASS: TestLiveMigrateAutoBody`. `go test -run` exits 0
  with `[no tests to run]` when the test is missing, so `require_pass` is what
  catches a patch that lost its test hunk
- Runs `TestHypervisorCreatedWithDefaultHighAvailability` and
  `TestTraitsInSyncSetsTraitsUpdated`, the tests of patches 0002 and 0003, in
  one `go test` of `./internal/controller/`, and fails unless the log shows the
  top-level `--- PASS:` line of each. The `-run` expression does not match the
  package's Ginkgo entry point, `TestControllers` in `suite_test.go`, so the
  run needs no envtest binary. The space after each test name in the grep
  keeps a subtest's PASS line from matching
- Runs `TestServiceClientInterface` and `TestProviderClientCACert`, the tests of
  patches 0004 and 0005, in one `go test` of `./internal/openstack/`, and fails
  unless the log shows `--- PASS: TestServiceClientInterface ` and
  `--- PASS: TestProviderClientCACert ` with the same trailing space. The
  `-run` expression does not match that package's Ginkgo entry point,
  `TestOpenstack` in `suite_test.go`, so the suite does not run
- Builds `./cmd` with `CGO_ENABLED=0` and upstream's ldflags, with the version
  set to `sha-<commit>`, the tag the image is published under, and installs it
  as `bin/manager`. `manager --version` therefore prints
  `manager sha-<commit> (linux/<arch>) <commit>`. Upstream's `generate` step
  is skipped: the generated files are committed

`nix log .#openstack-hypervisor-operator-image.manager` shows the `--- PASS:`
lines of a build.

**Why `main`:** `main` has the required `--agent-namespaces` flag, the
offboarding taint and parallel migrations in an Eviction
(`--eviction-concurrency`). The latest tag, v1.2.3, has none of them. Upstream
publishes a chart for every `main` commit, version `1.2.3+sha-<short>` with
`appVersion` `sha-<full commit>`, and that chart renders the image as
`<repository>:<appVersion>`. Upstream pushes no image under that tag for a
`main` commit, only a moving `latest`. This image is published as
`sha-<commit>`, so the chart of the pinned commit runs it with only the
repository overridden.

**Source patches:** five files under
`images/openstack-hypervisor-operator/patches/`, applied in order. Each brings a
plain Go test outside upstream's Ginkgo suite, which the build step runs.

`0001-eviction-let-nova-choose-block-migration.patch`. Upstream's `liveMigrate` (`internal/controller/eviction/controller.go`) asks
Nova for a live migration with `block_migration: false`. Nova refuses that for
a server on the hypervisor's local disks with `InvalidSharedStorage`. Every
server on the metal-stack lab boots from a local disk, so the Eviction cannot
move it. From compute microversion 2.25 on, Nova accepts the string `"auto"`
and chooses block migration per server. gophercloud types
`LiveMigrateOpts.BlockMigration` as `*bool`, so the patch adds a
`LiveMigrateOptsBuilder` of its own that sends
`{"os-migrateLive": {"block_migration": "auto", "host": null}}`, plus the plain
Go test `TestLiveMigrateAutoBody` that pins the body; no upstream test pins
it.

`0002-hypervisor-make-the-high-availability-default-configurable.patch`.
Upstream's `HypervisorController.Reconcile`
(`internal/controller/hypervisor_controller.go`) creates every `Hypervisor`
with `spec.highAvailability: true`, and onboarding then waits for the
`HaEnabled` condition, which only SAP's kvm-ha-service sets. The patch adds the
flag `--default-high-availability` (default `true`, upstream's behaviour) and
writes its value on create; an existing `Hypervisor` keeps its value.
`TestHypervisorCreatedWithDefaultHighAvailability` reconciles a Node with the
fake client and asserts `true` for the default and `false` once the flag's
variable is `false`. The lab release sets the flag to `false`.

`0003-traits-report-traitsupdated-when-nothing-differs.patch`. Upstream's
`TraitsController.Reconcile` (`internal/controller/traits_controller.go`) sets
`TraitsUpdated` only on the path that calls Placement, so only when a custom
trait differs, while onboarding and the aggregates controller wait for
`TraitsUpdated=True`. The patch sets the condition, reason `Succeeded` and the
message `Custom traits are in sync`, when nothing differs, without calling
Placement and without writing `status.traits`. `TestTraitsInSyncSetsTraitsUpdated`
runs the controller with no Placement client: the condition in `Handover`, no
second write on a repeat, and no condition in `Testing`.

`0004-openstack-select-the-catalog-interface-with-os-interface.patch`.
Upstream's `ServiceClientFromProvider` (`internal/openstack/service_client.go`)
builds every OpenStack client of the operator from an empty
`gophercloud.EndpointOpts`, so hvo reads the catalog's `public` endpoints and
no other. The patch reads the environment variable `OS_INTERFACE`: `public`,
`internal` or `admin` selects that interface, and unset or empty keeps
`public`, upstream's behaviour. Any other value, `Internal` included, is an
error before the catalog is read, and hvo exits at start. An error of the
catalog lookup, gophercloud's `ErrEndpointNotFound` when the catalog has no
endpoint of that interface, is returned unchanged.
`TestServiceClientInterface` builds a compute client on a provider whose
endpoint locator records the options it gets: for each of the three values,
for unset and empty, for `Internal`, `internalURL` and `internal` with a
leading space or a trailing newline (no lookup happens) and for a locator
error. The lab release sets `internal`, whose endpoints are the in-cluster
Service URLs.

`0005-openstack-read-the-ca-bundle-from-os-cacert.patch`. Upstream's
`NewProviderClient` (`internal/openstack/service_client.go`) logs in through
`clientconfig.AuthenticatedClient`, which reads no CA setting, so hvo verifies
Keystone and the catalog endpoints against the system roots of its process.
Behind a Gateway certificate from a private CA the first login fails. The patch
reads the path of a PEM file from the environment variable `OS_CACERT`. The
file's certificates replace the system roots of the OpenStack calls, with TLS
1.2 as the minimum, and every service client uses them. The rest of the process
keeps the system roots. A site with two CAs puts both into the file. Unset or
empty keeps upstream's behaviour. A file that cannot be read
(`OS_CACERT: reading <path>: ...`) and one without a certificate
(`OS_CACERT: <path> holds no PEM certificate`) are errors before any request,
and hvo exits at start. hvo reads the file when it starts, so a changed file
needs a restart. The variable takes a path and no inline PEM.
`TestProviderClientCACert` logs in to a local TLS server with its certificate,
also a second time through gophercloud's reauthentication. It expects an `x509`
error with the variable unset, with an empty one and with the certificate of
another CA, and no connection for a missing file, an empty one and two without a
certificate. The [worked release](../../guides/nova/connect-a-compute-cluster.md#_7-configure-the-hypervisor-operator)
for a compute cluster sets the variable, and the lab release does not.

Each patch header records `Upstream status: not submitted`. Their author
submits them upstream, and issue #1066 tracks them until `main` carries them.

**Tags:** CI publishes `ghcr.io/c5c3/openstack-hypervisor-operator` as
`sha-<hvo-commit>-<sha>` on every push, and on `main` also as
`sha-<hvo-commit>`, `upstream-<hvo-commit>` and `latest` (see the
[tag table](./build-images-workflow.md#release-independent-images)). The
upstream chart resolves `sha-<hvo-commit>`. That shape is a build artifact to
[Retention](./build-images-workflow.md#retention), which would delete it once a
newer pin holds `latest`, while a chart of the older pin still names it.
`upstream-<hvo-commit>` sits on the same manifest and is a keeper tag, so every
pin that reached `main` stays pullable under both tags.

**Pin moves:** Renovate tracks the `rev` key of
`images/openstack-hypervisor-operator/source.json` as a git-refs digest of
upstream `main`, weekly and without automerge (see
[Dependency Management](../../contributing/dependency-management.md)). The pull
request fails `nix-lock-check` until `make nix-lock` writes `hash` and
`vendorHash` for the new commit. Outside the Nix build and `hack/nix-lock.sh`,
`hack/ci-resolve-hvo-commit.sh` is the only parser of the pin in CI. A new
commit on which a patch no longer applies fails the build in the patch phase;
that patch is then re-cut against the new commit. Once upstream carries a
patch's change, the patch is dropped together with its checks in
`patch-checks.sh`: for 0001 `check_live_migrate_opts` and the
`TestLiveMigrateAutoBody` run, for 0002 and 0003 the test's name in the
controller `go test` run and its `require_pass`, and that run itself once
neither test is left, and for 0004 and 0005 the same in the `go test` run of
`./internal/openstack/`. With the last patch gone, `patches/` can go too.
A pin move also checks what
[Connect a Compute Cluster](../../guides/nova/connect-a-compute-cluster.md),
[Drain a Compute Node](../../guides/nova/drain-a-compute-node.md) and the
table [Namespaces on a compute cluster](../target-clusters.md#namespaces-on-a-compute-cluster)
say about hvo against the new commit, and updates the commit the two guides
name.

**Image contract check:** `tests/container-images/verify_hvo.sh` runs five
tests against a built image. `manager --version` names `sha-<pin>` and ends
with the pin. `manager --help` lists `-agent-namespaces` and
`-eviction-concurrency`, which v1.2.3 does not have, and
`-default-high-availability`, which only patch 0002 brings. The image runs
`/usr/bin/manager` as `65532:65532`, and its `io.c5c3.upstream-commit` label
equals the pin. The script reads the usage text instead of starting the binary
without flags: upstream logs its `--agent-namespaces is required` error before
it installs a logger, so that message never reaches the output. The fifth test,
`test_static_image_layout` of `tests/lib/static_image.sh`, checks the files and
the configuration of the distroless base that `nix/lib/static-image.nix` stands
in for.

Its build, verification and tag scheme are described in
[build-hvo / merge-hvo-image / verify-hvo-image](./build-images-workflow.md#build-hvo-merge-hvo-image-verify-hvo-image).

### kvm-node-agent

**Location:** `images/kvm-node-agent/source.json` (the pin), `manager.nix` and
`patch-checks.sh` (the build), `image.nix` (the image)

kvm-node-agent (kna) from `cobaltcore-dev`, compiled by Nix from a pinned
commit of its upstream `main` branch with the patches under
`images/kvm-node-agent/patches/` applied. The agent runs on every hypervisor
node: it reports libvirt's state into the node's `Hypervisor` and installs the
node's libvirt TLS files under the host's `/etc/pki`.
`deploy/overlays/metal-stack/hypervisor/kna-release.yaml` runs it with the upstream
Helm chart of the same commit (see
[Lab hypervisors](../infrastructure/infrastructure-manifests.md#lab-hypervisors)).

| Property | Value |
| --- | --- |
| Build | `buildGo127Module` of `nixpkgs-images` ([Nix Image Build](./nix-image-build.md#source-built-images)) |
| Runtime base | none; `nix/lib/static-image.nix`, the stand-in for `gcr.io/distroless/static:nonroot` |
| Version pin | `rev` in `images/kvm-node-agent/source.json`, a 40-character commit of upstream `main` (`hack/ci-resolve-kna-commit.sh` prints it), with `hash` and `vendorHash` |
| User | `0:0` (see [Design Deviations](#design-deviations)) |
| Entrypoint | `/usr/bin/manager` |
| Label | `io.c5c3.upstream-commit`, set to the pinned commit |

**Build (`manager.nix`):**

- Fetches the pinned commit of
  `https://github.com/cobaltcore-dev/kvm-node-agent` by commit and NAR hash,
  downloads the Go modules against `vendorHash` and applies every `*.patch`
  under `patches/`, as for
  [openstack-hypervisor-operator](#openstack-hypervisor-operator)
- Runs `patch-checks.sh` in its `checkPhase`. The script refuses to run as
  root and runs the two tests patch 0001 brings in one `go test` of
  `./internal/certificates/`: `TestUpdateTLSCertificateKeyMode` and
  `TestUpdateTLSCertificateKeyGroupNotPermitted`. The build fails unless the
  log shows each test's `--- PASS:` line followed by a space, which a
  subtest's line does not match. A test binary exits 0 with
  `testing: warning: no tests to run` when a test is missing, so
  `require_pass` is what catches a patch that lost its test file. The second
  test skips as root and prints `--- SKIP`; Nix builds as a build user, and
  `refuse_root` fails a build that runs as root before any test.
  `tests/unit/images/kna_patch_test_guard.bats` runs both functions
  against such logs and a stubbed `id`
- Builds `./cmd` with `CGO_ENABLED=0` and upstream's ldflags without the
  build date, with the version set to `sha-<commit>`, the tag the image is
  published under, and installs it as `bin/manager`. `manager --version`
  therefore prints `manager version sha-<commit> ()`; the parentheses hold
  the unset build date. Upstream's `generate` step is skipped: the generated
  files are committed

**Why `main`:** upstream publishes a chart for every `main` commit, version
`0.2.0+sha-<short>` with `appVersion` `sha-<full commit>`, and that chart
renders the image as `<repository>:<appVersion>`. Upstream pushes no image
under that tag: `ghcr.io/cobaltcore-dev/kvm-node-agent:sha-<commit>` answers
404. A fix the agent needs on hosts outside SAP ships here as a patch while it
is proposed upstream. This image is published as `sha-<commit>`, so the chart
of the pinned commit runs it with only the repository overridden.

**Source patch:**
`images/kvm-node-agent/patches/0001-certificates-restrict-private-key-file-modes.patch`.
Upstream's `UpdateTLSCertificate` (`internal/certificates/manage_libvirt.go`)
writes every file of the node's TLS Secret with mode 0644, the private key
included (#1175). Every local user of the node can then read the key that
authenticates it to every libvirtd of its migration domain. With the patch:

- `libvirt/private/serverkey.pem`, `qemu/server-key.pem` and
  `ch/server-key.pem` get mode 0600, and the six certificate files keep 0644.
  A key target that a later upstream commit adds gets 0600 too.
- When the environment variable `PKI_KEY_GROUP` holds a numeric group ID,
  `qemu/server-key.pem` and `ch/server-key.pem` get that group and mode 0640.
  With native TLS migration, QEMU opens its key itself, as the user it runs
  as, and Cloud Hypervisor reads its own the same way.
  `libvirt/private/serverkey.pem` keeps mode 0600, but it holds the same key,
  and libvirt's client key links to it: the group can read the key the node
  authenticates with to the libvirtd of its peers as well. Only a number is
  accepted, because the distroless image has no group database, and an
  invalid value fails the update before any file is written. The agent has to
  belong to the group or hold `CAP_CHOWN`; otherwise the update fails with
  `operation not permitted` and replaces no file. Unset or empty, the variable
  changes no group.
  The upstream chart has no value for it, so a host that needs it sets it
  with a post-renderer.
- Every file is written to a temporary file in its own directory, and the
  temporary files are renamed over their targets only once all of them are
  written. `os.WriteFile` keeps the mode of a file that already exists, so the
  rename is what tightens a key an earlier version left at 0644. It needs
  write permission on the directory and no `CAP_FOWNER`, and no reader sees a
  partly written key. A write that fails leaves the files of the previous
  Secret in place instead of a new certificate beside an old key.

The agent writes the files only when the Secret's `resourceVersion` changes,
so a node keeps the keys it has until its certificate is reissued.
`TestUpdateTLSCertificateKeyMode` walks the PKI directory in eight subtests and
fails for any file with the key's content that is not a key target, for a key
file with another mode or group, and for any other file whose mode is not
0644. `TestUpdateTLSCertificateKeyGroupNotPermitted` sets a group the process
does not belong to and expects a failed update that leaves every file of the
previous Secret in place and no temporary file behind. A root process may give
a file any group, so that test skips as root, and the build runs it as a Nix
build user.
The patch header records `Upstream status: not submitted`. Its author submits
it upstream; #1175 stays open until upstream `main` carries the change, and
issue #1066 tracks it.

**Tags:** CI publishes `ghcr.io/c5c3/kvm-node-agent` as
`sha-<kna-commit>-<sha>` on every push, and on `main` also as
`sha-<kna-commit>`, `upstream-<kna-commit>` and `latest` (see the
[tag table](./build-images-workflow.md#release-independent-images)). The
upstream chart resolves `sha-<kna-commit>`, and `upstream-<kna-commit>` keeps
that manifest through [Retention](./build-images-workflow.md#retention), as
for openstack-hypervisor-operator.

**Pin moves:** Renovate tracks the `rev` key of
`images/kvm-node-agent/source.json` as a git-refs digest of upstream `main`,
weekly and without automerge (see
[Dependency Management](../../contributing/dependency-management.md)). The pull
request fails `nix-lock-check` until `make nix-lock` writes `hash` and
`vendorHash` for the new commit. Outside the Nix build and `hack/nix-lock.sh`,
`hack/ci-resolve-kna-commit.sh` is the only parser of the pin in CI. The lab's
chart ref in `deploy/overlays/metal-stack/hypervisor/sources.yaml` moves with the pin
by hand, and `tests/unit/deploy/metal_stack_hypervisor.bats` fails while the
chart's short SHA differs from it. A new commit on which the patch no longer
applies fails the build in the patch phase; the patch is then re-cut against the
new commit. Once upstream carries the change, the patch goes together with its
two test runs in `patch-checks.sh`, and with the last patch `patches/` can go
too.

**Image contract check:** `tests/container-images/verify_kna.sh` runs five
tests against a built image. The first line of `manager --version` is
`manager version sha-<pin> ()`. `manager --help` exits 0 and lists
`-health-probe-bind-address`, the flag the chart passes; a binary that needed
a C library would not start on the static base at all. The image runs
`/usr/bin/manager` as `0:0`, and its `io.c5c3.upstream-commit` label equals
the pin. The fifth test is the static-image check of `verify_hvo.sh`.

Its build, verification and tag scheme are described in
[build-kna / merge-kna-image / verify-kna-image](./build-images-workflow.md#build-kna-merge-kna-image-verify-kna-image).

## Release Configuration

Release source refs, upper constraints and extra packages live under
`releases/<release>/` (e.g. `releases/2026.1/`). Constraint overrides live
under `overrides/<release>/`; Tempest service configuration lives under
`tests/tempest/`. `make nix-lock` resolves release and test refs and
dependency inputs into the locks under `nix/locks/`. Updating a source ref or
dependency pin requires changing its input and regenerating the locks. For
container-image builds, adding a service also requires its image definition,
verification and CI changes; these release files alone are not sufficient.

### source-refs.yaml

**Location:** `releases/<release>/source-refs.yaml`

Maps each OpenStack component to a git ref (tag, branch, or commit SHA) specifying
the version to build.

**Format:**

```yaml
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

keystone: "28.0.0"
```

Each key is a service name matching the image directory under `images/`. Values
are quoted strings representing git refs — typically release tags (e.g., `"28.0.0"`).

To add a service's upstream source reference, add a line:
`<service>: "<git-ref>"`.

### upper-constraints.txt

**Location:** `releases/<release>/upper-constraints.txt`

Contains pinned Python dependency versions from the OpenStack requirements repository
(`stable/<release>` branch). This file is committed as-is from the upstream repository
to enable Renovate tracking and `git diff` for constraint changes.

**Format:**

```text
cryptography===44.0.0
oslo.limit===2.8.0
keystonemiddleware===10.9.0
```

Each line pins a single package using the `===` (arbitrary equality) operator. This is
the standard format used by OpenStack's global requirements process.

**Source:** `https://raw.githubusercontent.com/openstack/requirements/stable/<release>/upper-constraints.txt`

### extra-packages.yaml

**Location:** `releases/<release>/extra-packages.yaml`

Defines per-service Python extras and additional pip packages that are not part of the
core OpenStack package. `hack/nix-lock.sh` reads both into each lock under
`nix/locks/`.

**Format:**

```yaml
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

keystone:
  pip_extras:
    - ldap
  pip_packages: []
```

| Key | Purpose |
| --- | --- |
| `<service>.pip_extras` | Bare Python extra names combined with the project name to form the dependency of the lock (e.g. `keystone[ldap]`). |
| `<service>.pip_packages` | Additional pip packages locked and installed alongside the service. Use an empty list (`[]`) when none are needed. |

No block carries `apt_packages`: every image names its runtime packages in
`images/<name>/image.nix`, and `verify_release_config.sh` fails a block that
carries the key.

To add packages for a new service, add a new top-level key matching the service name
with a `pip_extras` list, then run `make nix-lock`.

`nova-compute` is the one key that is not a service. It configures the image of
`images/nova-compute/`, which is built from the `nova` lock and has no
`source-refs.yaml` key of its own: `hack/nix-lock.sh` writes its
`pip_extras` and `pip_packages` into the `nova-compute` dependency group of
the nova lock. `verify_release_config.sh` checks the block, `image.nix` and
the group through its `DERIVED_IMAGES` list.

## Constraint Overrides

The constraint override system allows selective modification of individual package
pins in `upper-constraints.txt` without replacing the entire file. This is useful for
applying security fixes or version bumps for individual packages.

### Override Format

Override files are placed at `overrides/<release>/constraints.txt`. Each line is one
of three types:

| Syntax | Action | Example |
| --- | --- | --- |
| `package===version` | Set the pin for `package`: an existing pin is removed and the line is appended, so a package without a pin gets one | `cryptography===44.0.1` |
| `-package` | Remove `package` from constraints entirely | `-oslo.messaging` |
| `# comment` or blank | Skipped (no action) | `# Security fix for CVE-2025-1234` |

**Example override file** (`overrides/2026.1/constraints.txt`):

```text
# Security fix: bump cryptography for CVE-2025-1234
cryptography===44.0.1

# Remove oslo.messaging pin to allow newer version
-oslo.messaging
```

**Real-world use — the horizon self-pin:** `upper-constraints.txt` pins `horizon===`
itself (unlike keystone, which never appears there). A source install with
`--constraint` refuses to install the horizon source tree against its own pin, so
`overrides/<release>/constraints.txt` ships a `-horizon` removal line for every
release. The git ref in `source-refs.yaml` stays the single source of truth for what
is built, independent of the upstream pin.

### Script Usage

**Location:** `scripts/apply-constraint-overrides.sh`

```bash
# Apply overrides for the 2026.1 release
./scripts/apply-constraint-overrides.sh 2026.1
```

**Behavior:**

| Condition | Result |
| --- | --- |
| `overrides/<release>/constraints.txt` exists | Each line is processed: a `package===version` line deletes any existing pin with `sed` and is appended to the file, a `-package` line deletes the pin with `sed` |
| `overrides/<release>/constraints.txt` does not exist | Script exits with code 0, no changes made (idempotent) |

The script reads `releases/<release>/upper-constraints.txt` relative to the current working
directory (must be invoked from the repository root) and modifies it in-place. It uses GNU
`sed -i` for modifications (default on Ubuntu/CI runners — BSD `sed` is not supported).

**Arguments:**

| Argument | Required | Description |
| --- | --- | --- |
| `<release>` | Yes | Release identifier (e.g., `2026.1`), used to locate `overrides/<release>/constraints.txt` |

## Local Build Instructions

Every image builds with Nix:

```bash
nix build .#keystone-2026_1-image && ./result | docker load
bash tests/container-images/verify_keystone.sh keystone:2026.1
```

Every `<name>-<rel_>-image` attribute of
[Nix Image Build](./nix-image-build.md#build-and-load-locally) works the same
way.

### Building nova-compute locally

The compute image builds from the nova lock of the release, with the
`libvirt-python` of its `nova-compute` group:

```bash
nix build .#nova-compute-2026_1-image && ./result | docker load

# Run the full image contract check
NOVA_COMPUTE_RELEASE=2026.1 bash tests/container-images/verify_nova_compute.sh nova-compute:2026.1
```

For 2026.2, build `.#nova-compute-2026_2-image` and check
`nova-compute:2026.2`. Without `NOVA_COMPUTE_RELEASE` the contract script finds
the release from the nova version inside the image. The first build per
`nixpkgs-images` revision compiles libvirt, which `libvirt-python` builds
against.

### Building libvirt locally

```bash
nix build .#libvirt-image && ./result | docker load

# Run the full image contract check
bash tests/container-images/verify_libvirt.sh libvirt:latest
```

The first build per `nixpkgs-images` revision compiles libvirt and QEMU.

### Building ovn locally

The build needs no source checkout and no token: the root flake fetches OVN at
the pinned `rev` and Open vSwitch at the pinned `ovs.rev` by their hashes
([Nix Image Build](./nix-image-build.md#source-built-images)).

```bash
nix build .#ovn-image && ./result | docker load   # Loaded image: ovn:26.03.2

# Print the pin the build used (26.03.2, without the leading v)
hack/ci-resolve-ovn-version.sh

# Run the full image contract check
bash tests/container-images/verify_ovn.sh ovn:$(hack/ci-resolve-ovn-version.sh)
```

Both projects are compiled from source, so the first build takes a while
unless the Cachix cache or the local store holds the build of the pin.
`nix build .#ovn-image.ovn` builds OVS and OVN without the image.

### Building openstack-hypervisor-operator locally

The build needs no source checkout and no token: the root flake fetches the
pinned commit, applies the patches and runs their checks itself.

```bash
nix build .#openstack-hypervisor-operator-image && ./result | docker load

# Print the pinned upstream commit
hack/ci-resolve-hvo-commit.sh

# Run the full image contract check
bash tests/container-images/verify_hvo.sh \
  openstack-hypervisor-operator:sha-$(hack/ci-resolve-hvo-commit.sh)
```

`nix log .#openstack-hypervisor-operator-image.manager` prints the
`--- PASS:` lines of `TestLiveMigrateAutoBody`,
`TestHypervisorCreatedWithDefaultHighAvailability`,
`TestTraitsInSyncSetsTraitsUpdated`, `TestServiceClientInterface` and
`TestProviderClientCACert`.

### Building kvm-node-agent locally

The build needs no source checkout and no token: the root flake fetches the
pinned commit, applies the patch and runs its two tests itself.

```bash
nix build .#kvm-node-agent-image && ./result | docker load

# Print the pinned upstream commit
hack/ci-resolve-kna-commit.sh

# Run the full image contract check
bash tests/container-images/verify_kna.sh kvm-node-agent:sha-$(hack/ci-resolve-kna-commit.sh)
```

`nix log .#kvm-node-agent-image.manager` prints the
`--- PASS: TestUpdateTLSCertificateKeyMode` and
`--- PASS: TestUpdateTLSCertificateKeyGroupNotPermitted` lines.

## Design Deviations

The implementation deviates from the original design document in four areas,
documented with `# DEVIATION` comments in the affected Nix expressions:

**Generic `openstack` user instead of per-service users:**

The original design's Keystone Dockerfile example creates a per-service user
(e.g., `groupadd keystone` / `useradd keystone`). The implementation uses a single
generic `openstack` user (UID/GID 42424) shared by all service images. This
reduces complexity: no service image needs its own user creation step.

`nix/lib/service-image.nix` carries the full `# DEVIATION` paragraph: the
Nix-built service and Tempest images run as the user that
`nix/lib/fhs-layout.nix` writes. Each service's `image.nix` carries a short
`# DEVIATION` comment pointing at it (`images/keystone/image.nix`,
`images/horizon/image.nix`, `images/glance/image.nix`,
`images/placement/image.nix`, `images/barbican/image.nix`,
`images/neutron/image.nix`, `images/cinder/image.nix`,
`images/nova/image.nix`, `images/nova-compute/image.nix`).

`images/ovn/image.nix` carries the comment for the other half of the same
decision. It is built without `nix/lib/service-image.nix`, so it carries the
`openstack` user and group itself, through the `fakeNss` entry of the FHS
façade: the
distro packages would install separate `openvswitch` and `ovn` users, and the
source build carries no such packaging. The `backup-shifter` image states the
same decision in the header comment of `images/backup-shifter/image.nix`, also
through the façade, because rclone brings no service account at all. The
`keystone-federation-proxy` image states it in
`images/keystone-federation-proxy/image.nix`: the sidecar runs as the same
user as the keystone container it fronts. One identity across all non-root images keeps the pod
security contexts uniform, and in the `OVNCentral` backup CronJob it lets the
`backup` init container and the `shifter` container share a single pod
security context.

**Root instead of the `openstack` user (libvirt):**

`images/libvirt/image.nix` keeps root and creates no `openstack` user, and
carries a `# DEVIATION` comment saying so. libvirtd has to run as root to
manage domains, devices and cgroups on the node. fakeNss writes the guest
accounts noble's libvirt packages created, with noble's IDs: the
`libvirt-qemu` user and the `libvirt` and `kvm` groups.

**Distroless and UID 65532 instead of the `openstack` user (openstack-hypervisor-operator):**

`images/openstack-hypervisor-operator/image.nix` creates no `openstack` user, and carries a `# DEVIATION`
comment saying so. The operator is a static Go binary, so it runs on
`nix/lib/static-image.nix`, the stand-in for the
`gcr.io/distroless/static:nonroot` base and the image the CobaltCore OpenStack
operator images run on (`nix/lib/operator-image.nix`), as that base's `nonroot`
user, UID 65532. Upstream's own image is Alpine with UID 4200. Its chart sets
only `runAsNonRoot: true` and no command, which any non-root user and the
image's `Entrypoint` satisfy.

**Distroless and UID 0 instead of the `openstack` user (kvm-node-agent):**

`images/kvm-node-agent/image.nix` creates no `openstack` user, and carries a `# DEVIATION` comment saying so.
The agent is a static Go binary on the same stand-in for the
`gcr.io/distroless/static:nonroot` base, but it runs as root (`User 0:0`)
instead of that base's `nonroot` user.
kna authenticates to the host's system bus and starts units there, and a
Debian host's dbus-daemon drops the connection of a UID it cannot resolve
(#1167). Upstream's own image is Alpine with `USER 42438:42438`, a user that
exists on SAP's hosts only. Every consumer of the image therefore runs the
agent as root unless its pod sets `runAsUser`: the upstream chart sets none
for the manager, and `runAsNonRoot: true` rejects the image.
