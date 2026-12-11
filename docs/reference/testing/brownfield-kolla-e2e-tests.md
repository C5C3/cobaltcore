---
title: Brownfield Kolla E2E Tests
quadrant: operator
---

# Brownfield Kolla E2E Tests

The suite `tests/e2e-brownfield-kolla/` runs phase 1 of the Keystone migration
of [#1943](https://github.com/C5C3/c5c3/issues/1943) against a Keystone that
Kolla-Ansible deployed. It seeds identity data, starts a continuous load against
the address clients use, and adopts that Keystone with an External-mode
`ControlPlane`. Through the adopted plane it registers a service, then removes
the registration and the plane again. The load must record no failed request
from start to end, and the Keystone must then hold the rows it held before the
adoption.

The External-mode suite of
[ControlPlane E2E Test Suites](./controlplane-e2e-tests.md) adopts a Keystone
fixture built from CobaltCore OpenStack's own image. This suite adopts one that
CobaltCore OpenStack did not build: Kolla-Ansible registers two endpoint
interfaces instead of three, authenticates its admin in the `Default` domain,
and puts HAProxy and a VIP in front of Keystone.

## Test bed

Kolla-Ansible 2026.1 deploys Keystone, MariaDB behind ProxySQL, Memcached and
HAProxy into a target container next to the kind cluster on a `self-hosted`
runner.

The target is `brownfield-kolla-host`, a privileged container with systemd as
PID 1 and a Docker daemon of its own, at 198.18.0.10 on the Docker network
`brownfield-kolla` (198.18.0.0/24), which the kind node joins. The VIP is
198.18.0.250, in the half of the subnet Docker never hands out. The container's
`/var/lib/docker` is the volume `brownfield-kolla-docker`, so Kolla's images and
volumes live on it and go with it. The deploy script makes every mount in the container shared, since
`kolla_toolbox` binds `/run` with shared propagation and systemd does not make
`/` shared inside a container. Nothing of the deployment touches the runner's
packages, sysctls, network links or `/etc`, and no step needs sudo.

`globals.yml` enables Keystone, turns off RabbitMQ and Fluentd, and sets
`prechecks_enable_host_ntp_checks: "no"`, since the container runs no time
daemon.

## Pinned inputs

Every input of a deployment is pinned but Kolla's images:

| Input | Pin | Moved by |
| --- | --- | --- |
| Kolla-Ansible | the commit `KOLLA_ANSIBLE_REF` of `hack/ci-kolla-deploy.sh` | Renovate, a digest of `stable/2026.1` |
| Base image of `brownfield-kolla-host` | `BASE_IMAGE` of `hack/ci-kolla-deploy.sh`, `ubuntu:24.04` at a digest | Renovate, a digest of the tag `24.04` alone |
| Ubuntu packages of `brownfield-kolla-host`, Docker among them | `APT_SNAPSHOT` of `hack/ci-kolla-deploy.sh`, a snapshot of the archive on `snapshot.ubuntu.com`, passed to `apt-get --snapshot`. It must not be older than the base image's packages, whose exact dependencies an older snapshot cannot satisfy. The base image has no CA bundle, so a throwaway build stage takes one from the current archive to reach the snapshot over HTTPS, and the snapshot's `ca-certificates` replaces it | hand, with a new base image |
| Python packages of the venv | `hack/ci-kolla-constraints.txt`, one `name==version` per package, passed to `pip install --constraint` | hand, with a new Kolla-Ansible commit |
| Ansible collections | `hack/ci-kolla-collections.yml`, one version per collection and a commit for `openstack.kolla`, installed with `ansible-galaxy collection install` in place of `kolla-ansible install-deps`, whose version ranges float | Renovate for the commit of `openstack.kolla`, a digest of `stable/2026.1`; hand for the others, with a new Kolla-Ansible commit |
| Kolla's images | none: `quay.io/openstack.kolla` rebuilds its `2026.1` tags daily and serves no manifest a tag moved away from, and Kolla-Ansible cannot pull by digest. `images.tsv` records the digest of each image a run pulled | nobody |

### Moving the pins

Three entries of `customManagers` in `renovate.json` follow `KOLLA_ANSIBLE_REF`,
the commit of `openstack.kolla` and `BASE_IMAGE`. A package rule groups their
digest updates as `brownfield-kolla`, scheduled before 6am on Monday and never
automerged. A second rule turns off every other update of `ubuntu` in
`hack/ci-kolla-deploy.sh`, since Kolla's 2026.1 images are built on Ubuntu
24.04. No rule follows `APT_SNAPSHOT`, the constraints or the Galaxy
collections: they are the resolved set of one Kolla-Ansible commit and one base
image.

A pull request of the group changes a `hack/ci-kolla-*` file, so it runs the
job `e2e-brownfield-kolla`. The job does not gate the pull request, so a
reviewer reads its result and its record before the merge, and the pull request
also carries the pins that move by hand:

- A new `KOLLA_ANSIBLE_REF`: install `kolla-ansible` at the new commit without
  constraints into a venv in the target's image, with the system site packages,
  and write the `name==version` of every package pip installed into
  `hack/ci-kolla-constraints.txt`. Run `kolla-ansible install-deps` once in that
  venv and pin each collection of `hack/ci-kolla-collections.yml` at the version
  `ansible-galaxy collection list` shows, keeping
  `community.library_inventory_filtering_v1`, which `community.docker` pulls in.
- A new `BASE_IMAGE`: move `APT_SNAPSHOT` to a snapshot that is not older than
  the packages of the new image, such as the day of the pull request. An older
  snapshot fails the target's image build with `held broken packages`.

## The suite

`hack/ci-kolla-deploy.sh` deploys the target and `hack/ci-kolla-probe.sh reach`
checks that kind and the target reach each other. Then the suite runs with

```bash
chainsaw test --config tests/e2e/chainsaw-config.yaml tests/e2e-brownfield-kolla/
```

The Test `brownfield-kolla` runs in the namespace `brownfield-kolla`, which
Chainsaw creates and deletes. Its scripts read `KOLLA_WORK` (default
`${RUNNER_TEMP:-/tmp}/brownfield-kolla`), the directory that holds
`target.env`, and `KOLLA_OUT`, which must be an absolute path because Chainsaw
runs a script in the suite directory. No script prints a password, a secret or
a token.

| Step | What it does | Waits |
| --- | --- | --- |
| `seed` | Reads `KOLLA_VIP` and `KOLLA_ADMIN_PASSWORD` from `target.env` as data and fails when the file is missing, holds no password, or names a VIP other than 198.18.0.250. Generates three values with `openssl rand -hex 16` and creates the Secrets `kolla-seed` and `kolla-admin-password` from mode-600 files. Runs the Job `kolla-seed` (`00-seed-job.yaml`), then the Job `kolla-inventory` (`06-inventory-job.yaml`) into `KOLLA_OUT/inventory-before.txt` | each Job, 300 s |
| `load-start` | Creates the ConfigMap `brownfield-load` from `load.py` and starts the pod `brownfield-load` (`01-load-pod.yaml`). Fails with the pod log when the pod ends first | `READY password`, `READY appcred` and `READY validate`, 120 s |
| `adopt` | Applies the `ControlPlane` `controlplane-kolla` (`02-controlplane-kolla.yaml`). Asserts `InfrastructureReady`, `DBCredentialsReady`, `AdminPasswordReady` and `KeystoneReady` with reason `ExternallyManaged`; no MariaDB, Memcached, Keystone, Horizon or Deployment in the namespace; `KORCReady` with reason `ApplicationCredentialMinted` and `CatalogReady` with reason `CatalogImported`. Then five catalog imports, four of them resolved with an id: the identity Service, the Region `RegionOne` and the `public` and `internal` Endpoints. The `admin` Endpoint import stays unresolved, since Kolla-Ansible registers no `admin` endpoint. The Job `kolla-openstack-verify` (`03-openstack-verify-job.yaml`) lists the catalog with `k-orc-clouds-yaml` and must print the identity service | `Ready=True`, 900 s; the imports, 120 s; the Job, 300 s |
| `register` | Applies the `KeystoneService` `nova` (`04-keystoneservice-nova.yaml`): a `compute` row with two endpoints and the account `nova` with the role `service`. The Job `nova-verify` (`05-nova-verify-job.yaml`) authenticates with the Secret `nova-credentials` and must show the `compute` service | `Ready=True`, 600 s; the Secret's password, 120 s; the Job, 300 s |
| `teardown` | Deletes the `KeystoneService`, then the `ControlPlane`. The registration's rows leave Keystone through the admin credential, so the `KeystoneService` goes while the `ControlPlane` still holds it. The load keeps running. Then runs the Job `kolla-inventory` into `KOLLA_OUT/inventory-after.txt` | each object gone, 300 s; the Job, 300 s |
| `load-verify` | Creates `/tmp/load.stop` in the load pod, writes the pod log to `KOLLA_OUT/load.log` and runs `python3 load.py evaluate --log "${KOLLA_OUT}/load.log" --summary "${KOLLA_OUT}/load.tsv"`. Then compares `inventory-after.txt` with `inventory-before.txt`. Fails when the pod log cannot be read, the evaluation fails or the files differ; the comparison runs in each case, so a difference in the rows leaves the load's verdict in `load.tsv` and an unreadable log leaves the rows that differ in the job log | `DONE`, 60 s |

The steps from `adopt` on carry a `catch` that writes the pod log to
`KOLLA_OUT/load.log`, so a red run keeps the load's records. The scripts source
their helpers from `lib.sh` in the suite directory. The order leaves room for
#1952, which adds the later phases of the migration between `register` and
`teardown`.

### Inventory

The Job `kolla-inventory` logs in as Kolla-Ansible's `admin` with its password
and lists every service, endpoint, region, user, project, domain and role of
the Keystone, and the application credentials of `admin`, one row per line with
the ids the client prints. The `seed` step writes these rows, sorted, to
`inventory-before.txt`, and the `teardown` step to `inventory-after.txt`. Equal
files show that the registration took its rows back out, that the deletion of
the `ControlPlane` left the identity rows it imported in place, that the
application credential it minted for `admin` is gone, and that `admin` still
gets a token with its password. On a difference the `load-verify` step prints
the rows that differ, `<` for before and `>` for after, and fails after it has
judged the load.

### Seeded data

The Job `kolla-seed` runs on `ghcr.io/c5c3/tempest:2026.1` against
`http://198.18.0.250:5000/v3`. Every password and the application credential's
secret reach it through `secretKeyRef`. It creates the kinds #1946 lists for its
fixture, so #1952 can read them back after the migration:

| Kind | Created as | Object |
| --- | --- | --- |
| Domain | `admin` | `brownfield` |
| Project | `admin` | `brownfield-app` in `brownfield` |
| Users | `admin` | `brownfield-user` and `brownfield-trustee` in `brownfield` |
| Group | `admin` | `brownfield-group` in `brownfield`, with `brownfield-user` as member |
| Role assignments | `admin` | `member` for `brownfield-user` and `reader` for `brownfield-group` on `brownfield-app` |
| EC2 credential | `brownfield-user` | one, on `brownfield-app` |
| Application credential | `brownfield-user` | `brownfield-load`, with the secret of `kolla-seed` |
| Trust | `brownfield-user` | to `brownfield-trustee`, role `member` on `brownfield-app` |

The trust names its users, project and role by id, which the Job reads as
`admin` first: a `member` may not look them up by name. The Job ends by reading
each kind back and exits 1, naming the kind, when one is missing.

### The load

`load.py run` runs in the pod `brownfield-load` on the Tempest image, with the
standard library only. It runs three streams, one thread each, one request per
second with a 15 s timeout, until `/tmp/load.stop` exists:

| Stream | Request | Ok when |
| --- | --- | --- |
| `password` | `POST /auth/tokens` with the password of `brownfield-user`, scoped to `brownfield-app` (op `login`) | 201 with `X-Subject-Token` |
| `appcred` | `POST /auth/tokens` with the application credential `brownfield-load` by name, with the user and its domain (op `login`) | 201 with `X-Subject-Token` |
| `validate` | `GET /auth/tokens` with one token as `X-Auth-Token` and `X-Subject-Token` (op `validate`) | 200 |

Before its first validation the `validate` stream issues that one token with the
password (op `issue`) and validates it for the rest of the run, so it checks a
token issued before the adoption. Kolla-Ansible's token lifetime of 86400 s
outlasts the job. The password and the secret come from `LOAD_PASSWORD` and
`LOAD_APP_CREDENTIAL_SECRET`; without either, `run` exits 2 before any request.

Each request writes one JSON line, the record format of the chaos workload
(`tests/e2e-chaos/lib/workload.py`):

```json
{"t": 1765432100.123, "s": "appcred", "op": "login", "ok": true, "code": 201, "ms": 48, "msg": ""}
```

`msg` holds at most 200 characters, and the program replaces the password, the
secret and every token it got with `***` in it. A stream prints
`READY <stream>` after its first ok `login` or `validate` record, and `run`
prints `DONE` once the stop file exists and every stream has ended. A request
that fails is a record and never ends the run: an HTTP error records its status
as `code`, and a connection error, a timeout or a broken answer records
`code: null` with the exception's text. An exception of any other class ends
the run with its traceback and exit 1.

`load.py evaluate --log <file> [--summary <file>]` prints
`stream <s>: <ok> ok, <failed> failed` per stream and writes the same counts as
`<stream><TAB><ok><TAB><failed>` rows to the summary. It exits 0 when each stream
has at least one ok record, no record has `ok: false`, and the log holds `DONE`.
Otherwise it exits 1 with one `FAIL:` line per violation
(`stream <s>: <n> failed record(s)`, `stream <s>: no record`,
`the load printed no DONE`), followed by the first ten failed records as
`offending:` lines. It exits 2 when it cannot read the log, when the log is
empty, or when a line that starts with `{` is no load record. The start step
waits for `READY`, so no request has a warm-up exemption.

`tests/unit/ci/brownfield_kolla_load.bats` runs both commands against a stub
Keystone on 127.0.0.1, and `tests/unit/ci/brownfield_kolla_suite.bats` checks
the suite's manifests.

## The job

The job `e2e-brownfield-kolla` of `ci.yaml` runs the suite every night, on a
pull request that changes a file of the class `tests_brownfield_kolla`, and
under `ci:full`; [e2e-brownfield-kolla](../ci-cd/ci-workflow.md#e2e-brownfield-kolla)
lists its steps. It creates the kind cluster, audits the runner, deploys K-ORC,
the ControlPlane operators and Kolla-Ansible, probes reachability and runs the
suite. Whatever the suite returns, the job then sweeps the test bed, audits the
runner again and writes the record. It sets `continue-on-error: true`, so a red
run does not fail the pull request, and a reviewer reads its result before the
merge.

The job uploads two artifacts, each kept for 14 days:

| Artifact | Content |
| --- | --- |
| `e2e-brownfield-kolla-record` | The directory `KOLLA_OUT`: `record.md`, the files the record reads, `load.log` with every record of the load, `load.tsv`, and `inventory-before.txt` and `inventory-after.txt` |
| `e2e-brownfield-kolla-junit-report` | Chainsaw's JUnit report from `_output/reports/` |

`record.md` also goes into the step summary of the job. `target.env`, which
holds the admin password, stays in `KOLLA_WORK` under `RUNNER_TEMP` and never
reaches an artifact.

### A red night

On a scheduled run, the job `report-nightly-brownfield-kolla` reads the job from
the run's job listing and files a red one on the issue
`Nightly brownfield Kolla leg is red`, with `record.md` as the body and a link
to the run ([report-nightly-brownfield-kolla](../ci-cd/ci-workflow.md#report-nightly-brownfield-kolla)).
A skipped job files nothing there: it skips only when the image build failed,
and the chaos report files that night. Read a red night in this order:

1. The failed step of the job. A failed `Deploy Kolla-Ansible` shows the phase
   that failed in the Timings section of the record, and a failed
   `Probe reachability` the direction that failed in its Reachability section.
   A failed `Secure disk space` prints the free disk it found in the job log.
2. A failed `Run the suite`: the JUnit report names the step of the suite. When
   `load-verify` failed, the Load section counts the failed records per stream,
   and `load.log` in `e2e-brownfield-kolla-record` holds every record.
   `python3 tests/e2e-brownfield-kolla/load.py evaluate --log load.log` prints
   the `FAIL:` lines and the first ten failed records again. The `t` field of a
   record is a Unix time, which places the failure against the steps of the
   job log. When `load-verify` failed on the inventory, the rows its log prints,
   and `inventory-before.txt` and `inventory-after.txt` in the record, show
   what the teardown left in Kolla-Ansible's Keystone or took out of it.
3. A failed `Audit the runner`: the Residue section lists what the sweep left.
   The next kind cluster on that runner sweeps it again.
4. A change in Kolla's images: `images.tsv` lists the digest of each image the
   night pulled. A digest that differs from the last green night's record
   points at a new upstream build of a floating tag.

## Scripts

The four scripts `hack/ci-kolla-*.sh` source `hack/ci-kolla-common.sh`, which
holds the names of the test bed's Docker objects, the label
`cobaltcore.brownfield-kolla=true` every one of them carries, the defaults of
`KOLLA_WORK` and `KIND_CLUSTER`, and the prefix `KOLLA_HOST_ROOT` the tests put
in front of every host path. The scripts write into `KOLLA_OUT`. They exit 0 when done, 1 on a failure and 2 on a usage error, and
each failure prints an `::error::` annotation; the record script never exits 1.
Their tests live under `tests/unit/hack/ci_kolla_*.bats` and fake Docker and
kubectl; in the tests of the deploy and the sweep, a call to sudo, `ip`, `sysctl`
or `apt-get` fails the test.

### hack/ci-kolla-deploy.sh

`hack/ci-kolla-deploy.sh` takes no argument. It builds and starts the target,
installs Kolla-Ansible and its collections into a venv inside it from the pins
above, and runs `kolla-ansible prechecks --use-test-images`, `pull`, `deploy` and
`post-deploy` with the venv's `bin` first on `PATH`. It never runs
`bootstrap-servers`, which would reconfigure Docker and edit `/etc/hosts`.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_OUT` | `_output/brownfield-kolla` | Measurement directory |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/brownfield-kolla` | Working directory (mode 700), never uploaded. Holds `target.env` (mode 600) with the API address, the VIP and the admin password for the probes and the suite |
| `KIND_CLUSTER` | `cobaltcore` | kind cluster whose node joins `brownfield-kolla` |

Exit 0 means deployed. A failed phase records `failed` in `timings.tsv`, and the
script exits 1. The admin password is masked in the log, never on a command line
and never in `KOLLA_OUT`.

### hack/ci-kolla-sweep.sh

`hack/ci-kolla-sweep.sh [--audit]` removes what the test bed left on the runner and
reads no state from the job that left it. It runs in this order and skips a step
with nothing to remove:

1. Containers attached to a network labelled `cobaltcore.brownfield-kolla=true`
   without the label (the kind node) are disconnected, then the labelled
   containers, volumes and networks are removed, then the image
   `cobaltcore/brownfield-kolla-host:local`. Kolla's containers, volumes and images
   live in the target's Docker, on the labelled volume, and go with it.
2. `/tmp/brownfield-kolla` and `KOLLA_WORK`.

Docker is the runner user's own daemon, so the sweep needs no sudo. It does not
call `kolla-ansible destroy`: removing the target takes everything Kolla-Ansible
made with it. With `--audit` it changes nothing and prints
`residue: <kind> <name>` per leftover, then `audit: no residue` or
`audit: <n> residue`, and exits 1 on a residue.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/brownfield-kolla` | Working directory of the deploy script, removed in step 2 |
| `KOLLA_OUT` | (empty) | When set, appends `sweep` to `timings.tsv` and `after-sweep` to `disk.tsv` |
| `KOLLA_AUDIT_FILE` | (empty) | File the audit also writes its output to |

Exit 1 also covers a `docker` that cannot list what is there, since an empty list
would read as a runner with nothing left. Exit 2 covers a missing `docker`.

Every e2e job runs the sweep once before it creates its kind cluster, through
`hack/ci-create-kind-cluster.sh`, with `KOLLA_OUT` and `KOLLA_AUDIT_FILE`
unset. A run of `e2e-brownfield-kolla` that the runner lost leaves its target
behind, and the next e2e job on that runner removes it (see
[create-kind-cluster](../ci-cd/ci-workflow.md#composite-action-create-kind-cluster)).

### hack/ci-kolla-probe.sh

`hack/ci-kolla-probe.sh reach` reads `KOLLA_WORK/target.env` as data. Each check
runs one embedded Python program in the pod `kolla-probe` or in `kolla_toolbox`,
which takes the admin password from its environment. The pods, the Secret and
the NodePort Service `kolla-http` live in the namespace `kolla-probe`. Any other
probe name exits 2.

`reach` writes six rows to `reach.tsv`. From the pod: Keystone's `/v3` on the VIP
(`keystone-version`), a password login of `admin` (`keystone-token`), the server
greeting of ProxySQL on the VIP (`proxysql`) and of MariaDB on the API address
(`mariadb`), and Memcached's `version` (`memcached`). From `kolla_toolbox`: the
NodePort Service at the kind node's address on `brownfield-kolla` (`nodeport`).
The target reaches kind through a NodePort only, so no row reads a ClusterIP. The
probe fails on any row that is not `ok`.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_OUT` | `_output/brownfield-kolla` | Measurement directory |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/brownfield-kolla` | Directory that holds `target.env` |
| `KIND_CLUSTER` | `cobaltcore` | kind cluster |
| `WAIT_TIMEOUT` | `180s` | Wait for the probe pods |

### hack/ci-kolla-record.sh

`hack/ci-kolla-record.sh` takes no argument and writes `KOLLA_OUT/record.md` from
the files below, with the headings Environment, Timings, Disk, Images and
volumes, Memory, Reachability, Load and Residue. Load renders `load.tsv` as a
table `Stream | ok | failed`, and Residue renders `audit-final.txt`. A missing
file renders as `not measured`, and the script exits 0 with whatever it finds, so
a red run still uploads a record. Its one variable is `KOLLA_OUT`, with the same
default as above.

| File | Written by | Content |
| --- | --- | --- |
| `env.txt` | deploy | `key=value` facts: runner, OS, kernel, Kolla-Ansible commit, base image, archive snapshot, Docker and Python versions of the target; a fact whose command fails reads `unknown` |
| `timings.tsv` | deploy, sweep, the job | `<phase><TAB><seconds>`, or `failed`, per phase, a `sweep` row per sweep, and the `suite` row of the job's suite step |
| `disk.tsv` | deploy, sweep | `<point><TAB><used KiB><TAB><free KiB>` at `start`, `after-pull`, `after-deploy` and `after-sweep` |
| `images.tsv`, `volumes.tsv` | deploy | Kolla's images with digest and size, and its volumes with size |
| `memory.tsv`, `containers.txt` | deploy | `docker stats` per Kolla container, and their names |
| `audit-final.txt` | sweep `--audit` | the audit after the last sweep |
| `reach.tsv` | probe `reach` | `<direction><TAB><target><TAB><address><TAB><ok or fail><TAB><detail>` |
| `load.tsv` | `load.py evaluate` of the suite | `<stream><TAB><ok><TAB><failed>` per stream of the load |

The record counts the last row of each name in `timings.tsv` and `disk.tsv`, so
a repeated phase shows once.

## What stays on a runner

The sweep leaves two things behind:

- The BuildKit cache of the target's image build, which holds the base image's
  layers. The runner's own disk guard clears it once the Docker disk is 80% full
  after a job (see `hack/ci-ensure-disk-space.sh`).
- A loaded `ip_vs` module. Kolla-Ansible's `modprobe ip_vs` in the privileged
  target loads it into the runner's kernel, and nothing records whether it was
  loaded before, so the sweep does not unload it. The audit prints it as a
  `note:` line, which does not fail it.
