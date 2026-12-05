---
title: Adding a New Release
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->
# Adding a New Release

To publish a versioned bundle of the CobaltCore operators, follow the
[distribution release guide](./releasing-cobaltcore.md).

This checklist captures everything a new OpenStack release (e.g. `2026.2`)
touches. Most of the machinery auto-discovers release directories. The CI
build/test matrices scan `releases/*/` (`hack/ci-generate-build-matrix.sh`),
the per-operator release lists and the e2e image loads derive from
`source-refs.yaml` keys (`hack/ci-service-image-releases.sh`), Renovate's
custom managers glob `releases/**` and `overrides/**` (see
[Dependency Management](./dependency-management.md)), and Chainsaw discovers
new e2e suites recursively. The remainder is a finite, hand-enumerated list;
work through it top to bottom.

Every row applies once per service, and the service lists grow as services
are onboarded, so let the inventory script enumerate them for you. It prints
a `[DONE]` or `[TODO]` line per touch point for the target release, plus the
current value of every default-release reference:

```bash
bash .claude/skills/prepare-new-release/scripts/inventory-release-touchpoints.sh 2026.2
```

The version itself needs no code change: `release.ParseRelease`, the
`Pattern` marker on every `OpenStackRelease` field (the ControlPlane CRD and
the service CRDs), and the ControlPlane webhook regexp already accept any
`YYYY.N` with `N` in `{1,2}`. A change to the two-releases-per-year cadence
would have to update all three layers together.

## Release configuration in `releases/<version>/`

Copy the newest existing release directory as the template and adjust every
file:

- **`source-refs.yaml`**: one `service: "<tag>"` line per service, pinned to
  the upstream git tags of the coordinated release. The keys of this file are
  the service list: every key activates build, unit-test, and verify matrix
  entries for the release.
- **`test-refs.yaml`**: PyPI pins for `tempest` and every plugin the newest
  release pins (`keystone-`, `barbican-`, `neutron-`, and
  `cinder-tempest-plugin`), at versions current at the release date that the
  new `upper-constraints.txt` can install. `renovate.json` holds
  `neutron-tempest-plugin` for 2026.1 (`<3.3.0`: 3.3.0 imports
  `neutron_lib.services.pvlan`, which the neutron-lib 2026.1 constrains does
  not ship), in the one `packageRules` entry whose `matchFileNames` names
  `releases/2026.1/test-refs.yaml`; 2026.2 needs no hold. Decide per release,
  state the reason in a comment above the pin, and add a `packageRules` entry
  only when a hold is needed. Major updates are disabled under
  `releases/**/test-refs.yaml`, so older releases keep their tempest major.
- **`extra-packages.yaml`**: per-service `pip_extras` / `pip_packages`;
  usually carried over unchanged. A new tag can move runtime
  packages into extras (cinder 29.0.0 moved boto3, google-api-python-client
  and python-swiftclient into the `s3`, `gcs` and `swift` extras) or ship a
  wheel that omits a dependency (os-vif 5.2.1 without pyroute2);
  `tests/container-images/verify_<svc>.sh` and `hack/gen-option-catalog.sh`
  show both. Fix it in the new release's block only, so the older images do
  not change.
- **`upper-constraints.txt`**: a snapshot of the upstream `stable/<series>`
  upper constraints file.
- **`test-excludes/<svc>.txt`**: optional stestr exclude lists, consumed by
  `nix/lib/service-tests.nix`. Carry them over per service and re-triage:
  excludes that worked around bugs in the previous series may be fixed
  upstream. Every file's basename must match a `source-refs.yaml` key
  (`tests/container-images/verify_release_config.sh` Test 7). Record the
  first run of each suite in the file header (tag, test count, outcome), as
  `releases/2026.2/test-excludes/*.txt` do. A tag that drops the service's
  test driver (horizon 27.0.0 removed `tools/unit_tests.sh`) needs a branch
  in `nix/lib/service-tests.nix` keyed on the missing file (the
  `[ -f tools/unit_tests.sh ]` test) instead of on `RELEASE`. A test that
  fails only in the build sandbox goes into that file's sandbox exclude list
  instead, with its error.

`tests/container-images/verify_release_config.sh` validates the structure of
all of these; run it locally before pushing. Then run `make nix-lock`, which
writes the locks of the new release under `nix/locks/<version>/` (one per
`source-refs.yaml` key plus Tempest), and commit them: the flake builds one
image per lock and one unit-test run per service lock. Tempest has no unit-test
run. The `nix-lock-check` job fails until the locks match the release files.

## Build inputs outside `releases/`

Three more per-release inputs live elsewhere in the tree:

- **`overrides/<version>/constraints.txt`** (repo root, required). Carry it
  over from the previous release. `scripts/apply-constraint-overrides.sh`
  merges it into the constraints file before every image build and unit-test
  run. The `-horizon` line strips the `horizon===` pin that upstream
  `upper-constraints.txt` carries, so the source install can build against
  the release ref. The `lhafile===` line pins the LHA reader the glance
  image-import plugin loads, which has no upper-constraints entry of its own;
  `tests/container-images/verify_glance.sh` Test 11 fails when any
  `overrides/*/constraints.txt` lacks that pin.
- **`patches/<svc>/<version>/`**. Downstream source patches (cinder and
  glance carry some today). `hack/nix-lock.sh` lists them in the lock's
  `sources.json`, and `nix/lib/python-env.nix` applies them as derivation
  inputs to the fetched source before the image and the unit tests are built
  from it, so `make nix-lock` follows every added or retired patch. A missing
  directory builds the service unpatched without any error, so re-triage every patch of the
  previous release against the new upstream tag: carry it over while it
  still applies and is still needed, and drop it once the fix ships
  upstream. A patch without a twin in the new release says why in its own
  header (`No <version> twin: …`, see
  `.claude/skills/add-image-patch/references/patch-conventions.md`). The
  inventory script reports the service `[DONE]` once every patch of the
  previous release has a twin of the same slug or carries that sentence; a
  service whose patches all carry it needs no directory. The Source patch
  paragraphs of
  [Container Images](../reference/ci-cd/container-images.md) state the new
  release's outcome, patch or none. `test-service-images` runs the upstream
  unit suite against the patched source. The `add-image-patch` skill covers
  the patch format.
- **Option catalogs**, `operators/<op>/api/v1alpha1/catalogs/<version>.json`,
  one for every operator that has a `catalogs/` directory. The validating
  webhooks check `spec.extraConfig` against them and only warn, without
  validating, for a release that has no catalog. Generate each with
  `hack/gen-option-catalog.sh <op> <version> [image-ref]`, which runs the
  service image's own `oslo-config-generator`. It needs the built image: pass
  a locally built one while `ghcr.io/c5c3/<op>:<version>` is not published
  yet. `verify_release_config.sh` Test 8 requires the keystone and glance
  catalogs, and the build-images workflow's "Verify option catalog" step
  diffs several services' catalogs against a fresh extraction (`--check`).

  Each of the seven operators with a catalog has an `…EmbeddedReleasesParse`
  test in `operators/<op>/api/v1alpha1/option_catalog_test.go`; the tests pin
  catalog counts (`HaveLen(N)`) and keys (`HaveKey`). Raise them. Then diff the new catalog
  against the previous release's (run
  `jq -r '.sections | to_entries[] | .key as $s | .value.opts[] | "[\($s)] \(.)"'`
  on both files and compare the sorted outputs with `comm -23`) and resolve
  every option the operator renders (registered in
  `operators/<op>/api/v1alpha1/config_ownership.go`) that the new release
  dropped: gate the rendering on a release predicate and add a
  `reconcile_config` test case per release. `keystoneReleaseEnforcesScopeAlways`
  in `operators/keystone/internal/controller/reconcile_config.go` is the 2026.2
  precedent. An option the catalog dropped that the service still reads
  stays rendered and is pinned by a golden: neutron 29.0.0 still loads
  `[DEFAULT] api_paste_config` through `oslo_service.wsgi.Loader`.

## Tempest configuration: a hard CI dependency

`hack/ci-generate-tempest-matrix.sh` requires a `tests/tempest/<svc>-<slug>/`
directory (slug = version with `.` → `-`, e.g. `glance-2026-2`) for every
release and every service in its `ALL_TEMPEST_SERVICES` list. It checks all
of them before it emits a single entry, even when `TEMPEST_SERVICES` narrows
the legs that run.

::: warning
A missing directory for any one service fails **every** CI run with
`::error::Missing Tempest config directory`. A keystone-only clone blocks the
whole pipeline.
:::

For each service in `ALL_TEMPEST_SERVICES`, clone
`tests/tempest/<svc>-<prev-slug>/` to `<svc>-<slug>/`. Each directory holds
`tempest.conf`, `include-tests.txt`, `exclude-tests.txt`, and numbered fixture
files: one Keystone CR for its test run, and fourteen files in the current
Cinder stack, whose matrix entry deploys its own image, network, placement,
and compute services. The previous release
appears in three spellings, and every non-comment line must change:

- `<prev-slug>` (`2026-1`): CR, Service, Secret, and ConfigMap names,
  `app.kubernetes.io/instance` labels, hostnames in Job URLs and
  `keystoneEndpoint` fields, and `uri_v3` in `tempest.conf`;
- `<prev_slug>` (`2026_1`): database names such as
  `keystone_nova_tempest_2026_1`;
- `<prev>` (`2026.1`): every `tag:`, `openStackRelease:`, and
  `ghcr.io/c5c3/<img>:<prev>` reference, the tempest client image and the
  fake compute's nova image included.

A comment-preserving rewrite covers all three (BSD sed; GNU sed takes
`-i` without the empty argument):

```bash
sed -i '' -e '/^[[:space:]]*#/!{s/2026-1/2026-2/g; s/2026_1/2026_2/g; s/2026\.1/2026.2/g;}' \
  tests/tempest/*-2026-2/*
```

Then read the comments by hand, because some describe release-specific
behaviour. The CR names the CI job waits on come from the generator
(`keystone-tempest-<slug>`, `keystone-<svc>-tempest-<slug>`,
`<svc>-tempest-<slug>`, and the helper CRs of the neutron, cinder, and nova
legs), so renaming every slug keeps both sides aligned;
`tests/unit/ci/{neutron,cinder,nova}_e2e_matrix.bats` hold them together.
Re-triage `exclude-tests.txt` and `include-tests.txt` against the new plugin
versions (the `re-evaluate-on:` comments name them), and list the new
directories in
[Tempest Test Infrastructure](../reference/testing/tempest-test-infrastructure.md).

The `keystone-upgrade` matrix entry needs no edit. The generator reads its pair from
the last two `releases/*/` directories and reuses the newest
`tests/tempest/keystone-<slug>/`, so the new release moves it to the upgrade
from `<prev>` to `<version>`.

## Per-release e2e variants

Every service with a `tests/e2e/<svc>/basic-deployment/` suite needs a
`basic-deployment-<slug>/` variant for each non-default release. Clone
`basic-deployment-<prev-slug>/` and apply the same three-spelling rename: CR
and helper-CR names, databases, the slug-bearing resource names asserted in
`chainsaw-test.yaml`, and the `ghcr.io/c5c3/<svc>:<version>` references in
poke commands and Jobs. Leave `ghcr.io/c5c3/tempest:<default>` alone: the e2e
legs load one tempest tag, and every e2e fixture's Jobs run it whatever
release the suite deploys. A missed rename silently tests the wrong release,
and the suite still passes.

The rename reaches only names that carry the previous slug. Four 2026-1
variants (horizon, glance, placement, barbican) name their CR
`<svc>-basic-2026` and their database `<svc>_basic_2026`. A clone that keeps
those names collides with the running sibling, because the suites of one
`e2e-operator` job share the `openstack` Namespace
(`tests/e2e/chainsaw-config.yaml` sets `parallel: 4`). Name every slugged resource `<svc>-basic-<slug>` and
`<svc>_basic_<slug>`, and check with
`grep -rnE 'basic[-_]<year>([^-_0-9]|$)' tests/e2e/*/basic-deployment-<slug>/`.
Add the nova variant to `shard_two` in `.github/workflows/ci-e2e-operator.yaml`
(`tests/unit/ci/nova_e2e_matrix.bats` asserts every suite runs in one
shard), and add the suite's row, section and tree entry to the reference
pages that list suites
([Keystone E2E Tests](../reference/testing/keystone-e2e-tests.md),
[Cinder E2E Tests](../reference/testing/cinder-e2e-tests.md),
[Nova E2E Tests](../reference/testing/nova-e2e-tests.md)) and the shard list
in [CI Workflow](../reference/ci-cd/ci-workflow.md). A variant that fails on
an operator defect gets its own issue and keeps its assertion.

The plain `basic-deployment` suites cover the default release (their
fixtures pin the default tag), so only non-default releases need a suffixed
variant.

## Upgrade path

Every `tests/e2e/<svc>/release-upgrade/` suite and
`tests/e2e/keystone/upgrade-flow/` test the newest sequential transition, so
each moves to `<prev> -> <version>`:

- the start release in the service's own `NN-<svc>-cr.yaml` (`tag:`, plus
  `openStackRelease:` where the kind has one);
- the target in `NN-patch-upgrade.yaml`;
- keystone's `upgrade-flow/03-patch-downgrade.yaml`, which names the start
  release `<prev>`;
- helper CRs pinned at the target, such as nova's Keystone and Placement;
- the `installedRelease` and `ghcr.io/c5c3/<svc>:<v>` assertions in
  `chainsaw-test.yaml`;
- the Horizon suite's two `KEY_PREFIX` literals
  (`tests/e2e/horizon/release-upgrade/chainsaw-test.yaml`), and the one each
  `tests/e2e/horizon/basic-deployment*/` suite greps: `horizon-` plus the
  first 12 hex characters of `sha256("ghcr.io/c5c3/horizon:<v>")`,
  recomputed with
  `printf '%s' ghcr.io/c5c3/horizon:<v> | sha256sum | cut -c1-12`. Horizon
  has no `openStackRelease` and no `installedRelease`, so its suite moves on
  `tag:`, the image refs and these literals alone; the
  `check-release-wiring` audit does not see them;
- assertions that encode a launch mode of the start release, once the start
  moves past that boundary (the glance suite asserted the eventlet
  `glance-api` command while it started below 2026.1);
- the transition cases in `internal/common/release/release_test.go`:
  `TestIsSequentialUpgrade` accepts `<prev> -> <version>` and
  `<version> -> <next>` and rejects the skip from the release before
  `<prev>`, next to the `TestIsDowngrade`, `TestIsPatchOnly` and
  `TestParseRelease` cases.

`tests/e2e/nova/release-upgrade/01-catalog-setup-job.yaml` keeps
`ghcr.io/c5c3/tempest:<default>`, like every other e2e fixture Job.

The ControlPlane hop of `tests/e2e/c5c3/full-controlplane-keystone/` (Link 8)
moves to `<prev> -> <version>` as well:

- the start release in `00-controlplane-cr.yaml`,
  `05-neutronmetadataagent-cr.yaml` and `06-fake-compute.yaml`;
- the target in `08-patch-upgrade.yaml`;
- the `ghcr.io/c5c3/keystone:<v>` client pins of its `chainsaw-test.yaml`,
  which follow the start release;
- the sixteen service image refs of the `e2e-controlplane` job in
  `.github/workflows/ci-e2e-controlplane.yaml`, the eight services at both releases in both of
  its load steps, which `tests/unit/ci/e2e_controlplane_output.bats` checks
  against the fixtures.

`tests/unit/deploy/fake_compute_overlay.bats` compares `06-fake-compute.yaml`
with `deploy/overlays/kind/fake-compute/fake-compute.yaml`, which pins the default
release, so a `<prev>` that is not the default release reddens that test until
both agree.

The skip-level fixture (`upgrade-flow/02-patch-skip-level.yaml`) must keep
targeting a version that is neither under `releases/` nor the sequential
successor of the new release. That is what makes it a rejection test.

`tests/e2e/keystone/upgrade-abort/` needs no move. Its stuck patch pulls the
target from `registry.invalid/…`, so it wedges whatever releases exist; it
only has to start at a release that is still under `releases/`.

CI holds these moves. `tests/unit/ci/check_release_wiring_audit.bats` runs
the L6 layer of the `check-release-wiring` audit against the checkout under
`make test-shell`, on every pull request and every push to `main`. The test
fails when an upgrade suite or the ControlPlane hop tests another pair than
`<prev> -> <version>` or pins a release outside its pair. It also fails when
the skip-level target is under `releases/` or is the sequential successor of
the suite's target, and when an `upgrade-abort` suite does not wedge a
sequential upgrade that starts at a release under `releases/`. When the stuck
patch points at a `.invalid` registry, the abort patch must restore the start
tag, and the start repository where `NN-<svc>-cr.yaml` names one. The audit
does not read the abort patch of a stuck patch on the real repository. The
Horizon `KEY_PREFIX` literals, the launch-mode assertions and the
`TestIsSequentialUpgrade` cases stay outside the test, because L6 reads only
release pins and image repositories.

The testing pages
([Keystone](../reference/testing/keystone-e2e-tests.md),
[Cinder](../reference/testing/cinder-e2e-tests.md) and
[Nova E2E Tests](../reference/testing/nova-e2e-tests.md)) name the tested
transition and follow the move, as do the `Accepted Transitions` tables of
the glance, cinder and nova upgrade-flow pages and the `Valid Upgrade Paths`
table of [Keystone Upgrade Flow](../reference/keystone/keystone-upgrade-flow.md).

## Tests and docs that count releases

Some tests and pages enumerate the releases instead of discovering them, so
each gains the new release by hand:

- **Go release lists.**
  `grep -rnE '\[\]string\{("[0-9]{4}\.[12]",?[[:space:]]*)+\}' --include='*_test.go' operators internal`
  prints every one-line list, and the inventory script checks that each names
  the release; each gains it. Neither sees a list that spans several lines or
  a table row such as `{release: "2026.1", wantTag: "2026.1"}`: read the hits
  of `grep -rnE --include='*_test.go' 'release:[[:space:]]+"<prev>"' operators internal`
  (table rows, gofmt-aligned ones included) and
  `grep -rnE --include='*_test.go' '^[[:space:]]+"<prev>"[,}]' operators internal`
  (lists that span several lines), and extend the tables and lists that
  enumerate releases.
- **Shell suites that pin counts.**
  `tests/unit/hack/ci_resolve_e2e_images.bats` pins the image-map size
  and the per-service release lists, and `tests/unit/ci/nova_e2e_matrix.bats`
  the number of images the nova e2e job loads and the number of nova Tempest
  jobs.
- **Prose.** Run
  `grep -rnE -i '(both|two|three|four) (releases|tags)|either release|neither release|(twelve|thirteen|eighteen|nineteen|twenty-four|12|13|18|19|24) (Tempest )?legs' README.md docs --include='*.md'`
  and read every hit, then grep for `<prev> and <version>` with the real
  versions substituted. When a release changes the count words, add the new
  ones to the pattern. The 2026.2 run rewrote `README.md` and these pages:
  `docs/reference/ci-cd/{ci-workflow,build-images-workflow,container-images}.md`,
  `docs/reference/testing/{cinder-e2e-tests,nova-e2e-tests,tempest-test-infrastructure,sizing-calibration}.md`,
  `docs/reference/placement/index.md`, `docs/reference/neutron/index.md` and
  `docs/reference/nova/nova-crd.md`.

## Decision points

None of these are mechanical; decide and record each in the PR description:

- **Move the default release?** The default is named in the plain
  `basic-deployment` suites, `deploy/overlays/kind/controlplane/controlplane.yaml`
  (`openStackRelease`), the `hack/deploy-infra.sh` image preload, the
  `${VAR:-YYYY.N}` fallbacks in `hack/` (`RELEASE` in
  `run-tempest.sh`; `IMAGE_TAG` in
  `perf-reconcile-benchmark.sh` and `perf-token-baseline.sh`), the
  slug fallbacks of `hack/ci-run-tempest.sh` (`CONFIG_DIR` defaults to
  `tests/tempest/${SERVICE}-<slug>` and `SERVICE_K8S_NAME` to
  `${SERVICE}-tempest-<slug>`), the two `ghcr.io/c5c3/nova:<default>` refs of
  `deploy/overlays/kind/fake-compute/fake-compute.yaml` and the comment above them, the
  lab manifests `deploy/overlays/metal-stack/controlplane/controlplane-lab.yaml`
  and `deploy/overlays/metal-stack/hypervisor/compute.yaml`, the `Makefile`
  comment that names `neutron:<default>` for the multicluster target, the
  quick-start step `tests/unit/deploy/metal_stack_controlplane.bats` ties
  to the lab ControlPlane (`docs/quick-start-controlplane.md`), the image
  tags hard-coded in the `.github/workflows/ci-<job>.yaml` workflows of the E2E
  jobs (image-upgrade re-tagging and kind preloads), the tempest client image `ghcr.io/c5c3/tempest:<default>`
  that e2e fixture Jobs run, and several hundred release pins across the
  `tests/e2e*/` fixture trees. Moving the default is one coordinated sweep;
  the inventory script prints every current value and the pin count.
- **Retire the oldest release?** See the next section.
- **CI budget.** The first run with the new release records the minutes of
  `build-e2e-images`, every `e2e-operator` job and every Tempest job, and the
  `=== Disk use on the kind node(s) ===` block that
  `hack/ci-dump-diagnostics.sh` prints in each e2e job. A job that overruns
  its `timeout-minutes` or its disk gets its own issue (decision D6 of
  [#1276](https://github.com/C5C3/cobaltcore/issues/1276)).

## Removing an old release

Deleting `releases/<old>/` shrinks the matrices automatically, but the order
of the work is forced: `hack/ci-generate-tempest-matrix.sh` fails on a
release without its Tempest directories, and the catalog verifier fails on a
release without its catalogs. Retire a release in four steps, one pull request
each, and finish each step's gate before the next starts. Meta Issue
[#1321](https://github.com/C5C3/cobaltcore/issues/1321) and its four sub-issues
are the record of the last retirement.

1. **Move the default**, when the retiring release is the default. Change
   every default-release reference listed under
   [Decision points](#decision-points); the image lists of every e2e job in
   its `ci-<job>.yaml` workflow and the image-upgrade retag (`:<default>-upgraded`) with the keystone
   `image-upgrade` and `rolling-update-zero-downtime` fixtures that patch to
   it; the tempest client image of every e2e fixture Job; every pin under
   `tests/e2e*/` (the `invalid-*` corpora through their `_generate.py` and
   `make verify-invalid-cr-fixtures`); the placed-services pins and their
   preloads; the release pins of the ten operator upgrade suites under
   `tests/e2e-operator-upgrade/<op>-helm-upgrade/` (the copied fixtures and
   their `installedRelease` asserts) and `RELEASE` in
   `hack/ci-operator-upgrade-leg.sh`, which
   `tests/unit/hack/ci_operator_upgrade_leg.bats` holds in lockstep; and the
   metadata-agent memory phases. Re-pin the plain `basic-deployment` suites, and carry the
   release-specific assertions of the new default's `basic-deployment-<slug>`
   variants over before deleting those variants (decision D5 of #1321), with
   nova's `shard_two` entry and the shard list in
   [CI Workflow](../reference/ci-cd/ci-workflow.md). Update the shell tests
   that read `ci.yaml` or `deploy/`:
   `tests/unit/ci/{nova,cinder,neutron}_e2e_matrix.bats`,
   `tests/unit/ci/e2e_multicluster_output.bats`,
   `tests/unit/hack/ci_resolve_changes_nova_libvirt.bats`,
   `tests/unit/deploy/metal_stack_hypervisor.bats` and
  `tests/unit/hack/ci_resolve_e2e_images.bats`. Gate: every e2e matrix entry is
   green, and the inventory reports the new default at every decision point.
2. **Remove the release** in one pull request. Delete every
   `tests/tempest/<svc>-<old-slug>/` directory and its row in
   [Tempest Test Infrastructure](../reference/testing/tempest-test-infrastructure.md);
   every `tests/e2e/<svc>/basic-deployment-<old-slug>/` variant;
   `operators/<op>/api/v1alpha1/catalogs/<old>.json` in every operator;
   `overrides/<old>/` and every `patches/<svc>/<old>/`; the
   `tests/unit/renovate/*.bats` probes that pin a concrete
   `releases/<old>/` file (repoint them at a surviving release, or
   `make test-shell` breaks) and the per-release `renovate.json` rules whose
   `matchFileNames` name it; any upgrade-path suite that still starts at the
   old release, `upgrade-abort` included; the placed-services pins in
   `tests/e2e-multicluster/placed-services/` and their
   `e2e-multicluster` preloads in `ci-e2e-multicluster.yaml`, if they name the old release; and every
   default-release reference that still names it. Lower the `HaveLen(N)` and
   drop the `HaveKey("<old>")` of every `option_catalog_test.go`, with the
   deprecation tests keyed on the old catalog; fix every Go test fixture that
   pins the old release (the one-line `[]string` lists, `release:` table rows,
   `rendered["<old>"]` anchors, the nova pin goldens); and fix the shell tests
   that read the real tree (`tests/unit/hack/gen_option_catalog_*.bats`,
   `tests/unit/ci/{barbican,glance,horizon}_e2e_matrix.bats`). Update the
   comments in `releases/<other>/` and the surviving patch headers, drop the
   build pins that existed for the old images only, and move the `IMAGE=`
   defaults of `tests/container-images/verify_*.sh`. Decide whether the
   published images stay: `.github/workflows/cleanup-images.yaml` keeps bare
   release tags (decision D6 of #1321). When `<old>` is the oldest release
   keystone ships an image for, the nightly Performance workflow moves to the
   next one, and its `compare` exits 2 against `tests/perf/baseline.json`
   until the baseline names that release: dispatch `performance.yaml` on the
   branch, write the baseline from its artifact with `hack/perf-baseline.py
   write-baseline --release <new-oldest>` (see
   [Re-baselining](../reference/testing/reconcile-performance-benchmark.md#re-baselining)),
   and commit it in this pull request; `tests/unit/ci/performance_workflow.bats`
   fails until then. The code import of
   `tests/tempest/glance-2026-1/02-glance-cr.yaml` in
   [Filter web-download Image Imports](../guides/glance/filter-web-download-imports.md)
   moves when `2026.1` is the release being removed; the surviving twin needs
   the `# region glance-cr` marker first. Gate:
   `ALLOW_FLOOR_LAG=1 audit-release-wiring.sh --full` (the floor still names
   `<old>` until step 3, and the variable turns that one-release lag from an
   L8 `[FAIL]` into an `[INFO]`), `make test-shell`, and the
  build, verify, unit-test and Tempest jobs.
3. **Move the floor and remove the code only the old release reached.**
   `release.MinimumSupported` (`internal/common/release/release.go`) moves one
   line. The webhook unit tests, the `*-below-floor.yaml` fixtures of every
   `invalid-*` corpus (through `_generate.py`) and the release-floor
   paragraphs of the CRD pages and
   [Day-2 Operations](../guides/day-2-operations.md#minimum-supported-release)
   move their example value to the newly retired release. Every
   `AtLeast(<year>, <minor>)` gate or release predicate that every remaining
   release passes goes, with its arms and tests, and the CRDs are
  regenerated. Gate: unit, envtest and e2e are green, and `check-crd-drift`
  reports no findings.
4. **Docs, skills and gates.** Every mention of the old release falls into
   one of five classes: a default or example (moves to the new default), a
   transition example (moves one release forward), behaviour only the old
   release had (the prose describes what remains), a count of releases, tags
   or legs, and a value kept with its label (the release-floor examples,
   measurements and run records). Find them with
   `git grep -nE '<year>[._-]<minor>([^0-9]|$)'` (for `2026.1`:
   `git grep -nE '2026[._-]1([^0-9]|$)'`), the prose grep of
   [Tests and docs that count releases](#tests-and-docs-that-count-releases),
   and a `grep -rn -i` over `docs` for each behaviour the removed code
   implemented, such as a launch mode only the old release ran. Rewrite the upgrade tables and the events
   pages, the `prepare-new-release`, `check-release-wiring` and
   `add-image-patch` skills, and this checklist. Gate: the four audits under
   [Verification](#verification) and `npm run docs:build`.

## Verification

```bash
bash .claude/skills/prepare-new-release/scripts/inventory-release-touchpoints.sh 2026.2
bash .claude/skills/check-release-wiring/scripts/audit-release-wiring.sh --full
bash .claude/skills/check-service-parity/scripts/audit-service-parity.sh
bash .claude/skills/check-renovate-coverage/scripts/audit-renovate-coverage.sh
make test-shell
make chainsaw-lint
go test ./internal/common/release/...
npm run docs:build
```

Two repository [Claude Code skills](./claude-skills.md) support this
workflow: `prepare-new-release` walks the touch points and decision points
interactively, and `check-release-wiring` is the repeatable audit that
catches missing release configuration and orphan references. The audit's
`--full` mode also runs `verify_release_config.sh` and the CI matrix
generators.
