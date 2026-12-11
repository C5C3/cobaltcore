---
title: CI Workflow
quadrant: infrastructure
---

::: v-pre

# CI Workflow

Reference documentation for the GitHub Actions CI workflow.

Repeated E2E logic is factored into reusable shell scripts (`hack/ci-*.sh`) and a
composite GitHub Action (`.github/actions/setup-e2e-infra/`), reducing duplication
across every `e2e-*` job and the `tempest` job.

The `build-e2e-images` job centralises E2E image builds. It builds the images whose
sources the pull request changed and pushes those to GHCR under run-scoped tags
(`e2e-${run_id}-<orig_tag>`), then resolves every other image to the digest behind
the tag `main` last published. Both kinds go into the job's `image-map` output. The
`tempest` job and every `e2e-*` job except `e2e-infra` and `e2e-bgp-fabric` `docker pull` whatever the map
names via the `load-e2e-images` composite action and re-tag the images to their
canonical local references, so a pull request that touches one operator spends about
four minutes here instead of the 39 the full build took. The `cleanup-e2e-tags` job
prunes the run-scoped tags at the end of the workflow, with a nightly safety net in
`cleanup-images.yaml` for cancelled runs (GH-310).

## File Location

`.github/workflows/ci.yaml`, with the reusable workflows of its E2E jobs beside it
(`.github/workflows/ci-<job>.yaml`, see [Suite Workflows](#suite-workflows)) and
its path filters in `.github/ci-filters.yaml`.

The file uses the `.yaml` extension (matching `build-images.yaml` and
`deploy-docs.yaml`) and quotes the trigger key as `"on"` to prevent YAML boolean
interpretation.

## Suite Workflows

`ci.yaml` is the one entry point of CI. It holds the triggers, the permissions,
the concurrency group, the job dependencies and the rules that select each job,
and the jobs that need no cluster. Each E2E suite runs in a reusable workflow of
its own, which the job of the same name in `ci.yaml` calls with `uses:` and
`workflow_call`. The called workflow holds the suite's runner, wall, matrix,
environment and steps; the caller holds its `needs`, its `if` and the inputs it
passes, which are the image map of `build-e2e-images` and, where a leg needs
them, the matrix and the sizing flag of the `changes` job.

| Job in `ci.yaml` | Workflow with its steps | Gates the run |
| --- | --- | --- |
| [`build-e2e-images`](#build-e2e-images) | `.github/workflows/ci-build-e2e-images.yaml` | yes |
| [`e2e-infra`](#e2e-infra) | `.github/workflows/ci-e2e-infra.yaml` | yes |
| [`e2e-operator`](#e2e-operator) | `.github/workflows/ci-e2e-operator.yaml` | yes |
| [`e2e-operator-upgrade`](#e2e-operator-upgrade) | `.github/workflows/e2e-operator-upgrade.yaml` | yes |
| [`e2e-chaos`](#e2e-chaos) | `.github/workflows/ci-e2e-chaos.yaml` | yes |
| [`e2e-chaos-random`](#e2e-chaos-random) | `.github/workflows/ci-e2e-chaos-random.yaml` | yes |
| [`e2e-prometheus`](#e2e-prometheus) | `.github/workflows/ci-e2e-prometheus.yaml` | yes |
| [`e2e-controlplane`](#e2e-controlplane) | `.github/workflows/ci-e2e-controlplane.yaml` | yes |
| [`e2e-controlplane-sso`](#e2e-controlplane-sso) | `.github/workflows/ci-e2e-controlplane-sso.yaml` | yes |
| [`e2e-autoscaling`](#e2e-autoscaling) | `.github/workflows/ci-e2e-autoscaling.yaml` | yes |
| [`e2e-external-keystone`](#e2e-external-keystone) | `.github/workflows/ci-e2e-external-keystone.yaml` | yes |
| [`e2e-multicluster`](#e2e-multicluster) | `.github/workflows/ci-e2e-multicluster.yaml` | yes |
| [`e2e-orders-multicluster`](#e2e-orders-multicluster) | `.github/workflows/ci-e2e-orders-multicluster.yaml` | yes |
| [`e2e-ovn-overlay`](#e2e-ovn-overlay) | `.github/workflows/ci-e2e-ovn-overlay.yaml` | no |
| [`e2e-nova-libvirt`](#e2e-nova-libvirt) | `.github/workflows/ci-e2e-nova-libvirt.yaml` | no |
| [`e2e-bgp-fabric`](#e2e-bgp-fabric) | `.github/workflows/ci-e2e-bgp-fabric.yaml` | no |
| [`keystone-pressure`](#keystone-pressure) | `.github/workflows/ci-keystone-pressure.yaml` | no |
| [`tempest`](#tempest) | `.github/workflows/ci-tempest.yaml` | yes |

`e2e-operator-upgrade.yaml` keeps its name because `operator-upgrade.yaml` calls it
as well. The checks that need no cluster stay in `ci.yaml`, and so do the publish
jobs: their cosign certificates name `ci.yaml` as the signing workflow (see
[Cosign Signing](#cosign-signing)), and a called workflow would sign under its own
name instead.

A few rules follow from the split:

- **Check names.** The jobs of a called workflow run inside the CI run, under the
  name `<caller> / <job>`. The leg `e2e-chaos (pod, …)` shows as
  `e2e-chaos / e2e-chaos (pod, …)`, and `hack/ci-report-nightly-chaos.sh` matches
  that form.
- **Non-gating suites.** A job that calls a reusable workflow cannot carry
  `continue-on-error`, so each non-gating suite sets it on the job in its own
  workflow. Its failure leaves the called workflow, the caller and the run green.
- **Environment.** A called workflow does not inherit the `env` of `ci.yaml`. Each
  declares `REGISTRY`, `IMAGE_PREFIX` and `KIND_CLUSTER` itself, and none pins
  kind: the [`create-kind-cluster`](#composite-action-create-kind-cluster) action
  installs the `KIND_VERSION` of `hack/install-test-deps.sh`.
- **Permissions.** The caller grants the token, and the called workflow declares
  the same permissions at its top level; it can only lower them.
- **Change detection.** Every filter of `.github/ci-filters.yaml` that switches a
  suite on lists that suite's workflow, so an edit to the workflow runs the suite.
  `ci-e2e-operator.yaml`, `ci-build-e2e-images.yaml` and `ci-filters.yaml` sit in
  `ci_plumbing` beside `ci.yaml` and run the canary, and `publish_legacy` lists
  every file that used to be part of `ci.yaml`, so a push to `main` publishes what
  it published before. `tests/unit/ci/change_classes_wiring.bats` fails for a
  called workflow that no filter of a job lists.
- **Shared steps.** Steps that several suites repeat move into composite actions
  under `.github/actions/tests/`. The SSO and external Keystone jobs deploy their
  operators through `deploy-keystone-controlplane-operators`; the filters of both
  suites list it.
- **Tests.** `tests/lib/ci_yaml.sh` reads a job as it runs: `job_block` prints the
  caller in `ci.yaml` followed by the job of the workflow it calls, `job_workflow`
  names the file that holds a job's steps for a `yq` query, and `filter_block`
  reads `.github/ci-filters.yaml`. A helper that finds no such job, step or filter
  fails the test instead of returning an empty string.

## Trigger Events

The workflow triggers on four event types:

| Event | Scope | Description |
| --- | --- | --- |
| `push` | `branches: [main]` | Runs on every push to the main branch |
| `push` | `tags: ["v*"]` | Runs on every v-prefixed tag push (triggers publish and release jobs) |
| `pull_request` | `branches: [main]`, `types: [opened, synchronize, reopened, labeled]` | Runs on every pull request targeting main; the `labeled` type lets a `ci:*` label schedule jobs the paths alone did not |
| `schedule` | `cron: "0 22 * * *"` | The nightly chaos run against `main` at 22:00 UTC |
| `workflow_dispatch` | no inputs | The same run on demand, for example `gh workflow run ci.yaml --ref main` |

Most gate, test, and E2E jobs run **only on `pull_request` events** — they each carry a
`github.event_name == 'pull_request'` guard. `test-shell` is the exception. It carries no
guard and also runs on pushes to `main` and on tag pushes. A breakage that lands on `main`
therefore turns main's own run red at the commit that caused it, instead of surfacing on
the next PR branch. The `changes` job and `test-shell` also run on pushes. Beyond those,
pushes to `main` and tag pushes
(`v*`) run only the publish and release jobs (`build-and-push`, `merge-operator-images`,
`helm-push`, `helm-push-target-cluster`, `github-release`): the merged commit's PR was
already green, so the E2E suite is not re-run on push ("publish-only-on-merge"). On tag
pushes the `changes` job forces all areas and all operators active, so every operator's
images and charts are published regardless of which files the tagged commit touched.

A scheduled or dispatched run is the nightly chaos run of #1388. It runs `changes`,
`test-shell`, `build-e2e-images`, the seven [`e2e-chaos`](#e2e-chaos) matrix entries,
the random chaos run [`e2e-chaos-random`](#e2e-chaos-random) of #1395 and
`cleanup-e2e-tags`, and on a schedule [`report-nightly-chaos`](#report-nightly-chaos)
files what went red. Every other job keeps its `pull_request` or `push` guard and
skips.

The operator upgrade suites run after a push to `main` from a workflow of their own.
When the CI or the Build Images run of such a push succeeds,
`.github/workflows/operator-upgrade.yaml` runs the suite of every operator whose image
that commit published; see [e2e-operator-upgrade](#e2e-operator-upgrade).

## Change classes and labels

A pull request runs the jobs whose inputs it changes. The `changes` job
classifies the changed paths with `dorny/paths-filter`, and
`hack/ci-resolve-changes.sh` turns those classes into one flag per job. A job's
inputs are the code it tests, the images it loads, the suite it runs, and the
scripts it calls. Nothing runs because Go code changed somewhere else.

| Change class | Paths | What it schedules |
| --- | --- | --- |
| `<op>` (one per operator) | `operators/<op>/**` | that operator's Go gates, its `test` and `test-integration` legs, its `e2e-operator` leg and its `e2e-operator-upgrade` job. `c5c3` adds the four ControlPlane jobs and `e2e-orders-multicluster` |
| `nova_chart_egress` | `operators/nova/helm/nova-operator/templates/_helpers.tpl` | the `keystone` and `placement` `test` and `test-integration` legs, whose unit tests check the nova chart's Keystone and Placement egress rules |
| `image_<svc>` | `images/<svc>/**`, `nix/locks/*/<svc>/**`, `patches/<svc>/**`; `image_nova` also `images/nova-compute/**` | that service's `e2e-operator` leg; `image_keystone` also `keystone-pressure` |
| `keystone_pressure` | `hack/keystone-pressure-ab.sh`, `hack/dizzy.sh`, `tests/load/keystone-pressure/**` | `keystone-pressure` |
| `image_ovn`, `image_tempest` | the OVN and Tempest image sources (the Tempest locks included) | `image_ovn`: the ovn `e2e-operator` job; `image_tempest`: the Tempest image rebuild and `e2e-nova-libvirt` |
| `image_proxy` | `images/keystone-federation-proxy/**`, `flake.nix`, `flake.lock`, `nix/lib/**`, `hack/ci-nix-build-e2e-images.sh` | the keystone `e2e-operator` job and the federation proxy image rebuild |
| `image_libvirt` | `images/libvirt/**`, `nix/pkgs/libvirt.nix`, `flake.nix`, `flake.lock`, `nix/lib/**`, `hack/ci-nix-build-e2e-images.sh` | `e2e-nova-libvirt` and the libvirt image rebuild |
| `go_common` | `internal/**`, `go.work`, `.golangci.yml`, `flake.nix`, `flake.lock`, `nix/lib/operator-image.nix`, `nix/lib/static-image.nix`, `nix/lib/image-defaults.nix`, `hack/ci-nix-build-e2e-images.sh` | every operator's Go gates and operator image, every `e2e-operator` leg, every `e2e-operator-upgrade` job; a push publishes every operator image |
| `images_base` | `flake.nix`, `flake.lock`, `nix/lib/**`, `nix/pkgs/**`, `releases/**`, `scripts/**`, `overrides/**`, `hack/ci-nix-build-e2e-images.sh`, `hack/ci-service-image-releases.sh` | every service image, every Tempest image (one per release), every service operator's e2e leg |
| `tempest_src` and `tempest_<svc>` | `images/tempest/**`, `tests/tempest/**`, the Tempest scripts, the Tempest and plugin pins in `releases/*/test-refs.yaml` | `tempest`, narrowed to the services whose configuration changed; a pin bump runs every service |
| `tests_e2e_<op>` | `tests/e2e/<op>/**` and `tests/e2e/<op>-operator/**` (`tests/e2e/c5c3/**` and `tests/e2e/c5c3-operator/**` for c5c3); `tests/e2e/lib/**` for the seven service operators that run a `namespace-scoped-rbac` suite (keystone, horizon, glance, placement, barbican, cinder, nova); for ovn and neutron the three shared scripts their suites run, `tests/e2e/lib/assert-operator-env-clean.sh`, `assert-operator-metric-families.sh` and `assert-steady-state-events.sh`, and for both also `tests/e2e/lib/assert-networkpolicy-enforced.sh`, the NetworkPolicy probe their `network-policy-egress` suites and neutron's `network-policy` suite run; and the first two of them for c5c3, whose `env-key-material` suite runs the scan and whose `sizing-profile` suite runs the metric-family check | that operator's `e2e-operator` leg |
| `tests_controlplane`, `tests_controlplane_sso`, `tests_external_keystone` | the three ControlPlane suites; `tests_controlplane` also covers `deploy/overlays/kind/hypervisor-operator-fixtures/**`, whose `fixtures.yaml` the full-chain suite applies | the job that runs that suite |
| `tests_chaos`, `tests_multicluster`, `tests_orders_multicluster`, `tests_prometheus` | each suite's own tree; the two multicluster classes also cover `deploy/bases/target-cluster-access/**` | the job that runs it |
| `tests_chaos_random` | `tests/chaos-random/**`, `hack/chaos-random.sh`, `hack/dizzy-soak.sh`, `hack/dizzy-soak-runner.sh`, `deploy/overlays/metal-stack/dizzy-soak/**`, `tests/e2e-chaos/lib/consistency.sh` | `e2e-chaos-random` |
| `tests_operator_upgrade` | the inputs every operator upgrade suite shares: `tests/e2e-operator-upgrade/chainsaw-config.yaml`, `hack/ci-fetch-released-operator.sh`, `hack/ci-read-chart-version.sh`, `hack/ci-operator-upgrade-leg.sh`, `hack/ci-deploy-operator.sh`, `.github/workflows/e2e-operator-upgrade.yaml`, `hack/install-test-deps.sh` (the `KIND_VERSION` every job creates its cluster with) | every `e2e-operator-upgrade` job |
| `tests_operator_upgrade_<op>` (one per operator) | `tests/e2e-operator-upgrade/<op>-helm-upgrade/**`; cinder and nova also `tests/e2e/cinder/broker-vhost.sh`; keystone also `hack/ci-operator-upgrade-crd-window.sh`, which its suite calls, and `tests/e2e-operator-upgrade/keystone-helm-upgrade-pod-kill/**` with the `tests/e2e-chaos/lib/workload.sh` and `workload.py` that suite calls | that operator's `e2e-operator-upgrade` job |
| `tests_bgp_fabric` | `tests/e2e-bgp-fabric/**`, `deploy/overlays/kind/frr-k8s/**` | `e2e-bgp-fabric` |
| `e2e_infra` | `tests/e2e/infrastructure/**` | `e2e-infra` |
| `e2e_shared`, `e2e_openbao`, `ci_plumbing`, `makefile` | the deploy stack, the infra scripts, the shared composite actions, the workflow file, the remaining CI helpers | the canary: `e2e-infra` plus the keystone `e2e-operator` leg. `deploy/bases/shared-openbao/**` adds the barbican leg |
| `actionlint` | `.github/**` | `actionlint` and `zizmor` |
| `docs`, `helm` | as before | `docs` and `docs-overlay`, `helm-validate` |
| `target_cluster_chart` | `deploy/bases/target-cluster-access/**`, `hack/ci-helm-push.sh`, `hack/ci-cosign-sign.sh` | `helm-push-target-cluster` |
| `publish_legacy` | the wide paths a push publishes from | push events only, ignored on pull requests |

The canary is the deliberate gap. A change to the substrate every e2e job stands
on could break any of them, and running all of them costs about 450 runner
minutes. Instead it runs the infrastructure suite and one operator leg, and a
label asks for the rest.

### Labels

Seven labels add jobs. None of them ever removes one.

| Label | Schedules |
| --- | --- |
| `ci:full` | everything, and builds every image |
| `ci:tempest` | the Tempest legs of the services the pull request touches, plus the legs that deploy a changed `ovn` or `placement` operator (neither has a leg of its own), or the keystone legs when it touches none |
| `ci:chaos` | all seven `e2e-chaos` legs, and not `e2e-chaos-random`. `run-chaos` is an alias |
| `ci:controlplane` | `e2e-controlplane`, `e2e-controlplane-sso`, `e2e-external-keystone`, `e2e-autoscaling`, `e2e-orders-multicluster` |
| `ci:multicluster` | `e2e-multicluster`, `e2e-orders-multicluster` |
| `ci:pressure` | `keystone-pressure`, one leg per release that ships a Keystone image |
| `ci:measure-sizing` | `e2e-controlplane`, `e2e-controlplane-sso` and all thirteen Tempest legs, each with the [sizing measurement](#sizing-measurement). Neither `ci:full` nor a tag push implies it |

The `labeled` trigger means a label applied after the last push starts a run that
evaluates the new label set. A label outside this set resolves to nothing: the
`changes` job emits `noop=true`, every gated job skips, and the run lands in a
concurrency group of its own so it does not cancel the pipeline in flight. See
[Concurrency](#concurrency).

On a `v*` tag push every flag is forced on. On a push to `main` the operator
matrix keeps its publish semantics, driven by the `publish_legacy` class, so what
a merge publishes is unchanged.

### Sizing measurement

The `ci:measure-sizing` label makes the `changes` job emit
`measure-sizing=true`. `e2e-controlplane`, `e2e-controlplane-sso` and every
`tempest` leg then record what a VerticalPodAutoscaler recommender recommends
for the workloads in `openstack`, using four additions to the job:

| Addition | What it does |
| --- | --- |
| `WITH_VPA` on `Setup E2E infrastructure` | `true` under the label, empty otherwise. `hack/deploy-infra.sh` installs metrics-server and the recommender of `deploy/overlays/kind/vpa`, and removes the MariaDB CRD's scale subresource so the database StatefulSet can carry a VPA |
| `Start the sizing measurement` | Right after the setup: starts `hack/ci-vpa-recommendations.sh watch _output/sizing openstack` in the background. The watch applies an `updateMode: "Off"` VPA for every workload and saves each recommendation once a minute, so a workload a suite deletes keeps its last one |
| `Collect the sizing measurement` | After the last suite step, `always()`: stops the watch, takes a last snapshot and writes `recommendations.tsv` and `recommendations.md`, printing the table to the log. It fails the job when nothing was recorded; `gh run rerun --failed` repeats such a leg. The tempest legs set `MEASURE_LEG=<service>-<release>` for the TSV's comment line |
| `Upload the sizing measurement` | `always()`: uploads `_output/sizing/` as `sizing-e2e-controlplane`, `sizing-e2e-controlplane-sso` or `sizing-tempest-<service>-<release>`, kept 14 days |

Without the label the three steps skip and the banner of the setup step prints
`VPA recommender    : false`. [Sizing Calibration](../testing/sizing-calibration.md)
describes how the artifacts turn into the sizing figures. The node budget of Link 6z leaves the
metrics-server and recommender pods out, since the devstack it measures
installs neither.

## Environment Variables

Top-level environment variables centralise registry configuration and pin tool versions
for CI reproducibility:

```yaml
env:
  REGISTRY: ghcr.io
  IMAGE_PREFIX: ghcr.io/c5c3
  CONTROLLER_GEN_VERSION: v0.22.0
  GOFUMPT_VERSION: v0.12.0
  GOLANGCI_LINT_VERSION: v2.14.0
  HELM_VERSION: v4.3.1
```

`REGISTRY` and `IMAGE_PREFIX` are referenced by the publish jobs (`build-and-push`,
`merge-operator-images`, `helm-push`, `helm-push-target-cluster`) to construct image
names and registry URLs. The workflows the E2E jobs call do not inherit this env, so
each declares `REGISTRY`, `IMAGE_PREFIX` and `KIND_CLUSTER: cobaltcore` itself, the
kind cluster name that mirrors the `CLUSTER_NAME` default in `hack/deploy-infra.sh`.

No workflow pins kind. The `create-kind-cluster` composite action installs the
`KIND_VERSION` of `hack/install-test-deps.sh`, the version local development
installs, for every E2E job, for the reusable
`.github/workflows/e2e-operator-upgrade.yaml`, for the nightlies
`.github/workflows/performance.yaml` and `.github/workflows/flux-path.yaml`, and
for `.github/workflows/spike-kolla-keystone.yaml`.
`helm/kind-action` defaults to v0.31.0, whose kindnetd does not enforce NetworkPolicy
egress against the post-DNAT destination; the one pin keeps CI on the enforcing build
and in lockstep with local development. Renovate bumps it in
`hack/install-test-deps.sh` alone, and
`tests/unit/renovate/workflow_pins_custommanager.bats` and
`tests/unit/ci/create_kind_cluster_wiring.bats` fail when a workflow pins kind
again.
`CONTROLLER_GEN_VERSION` is used by `verify-codegen` to pin controller-gen to a specific
version. `GOFUMPT_VERSION` is used by `format-check` to pin gofumpt to a specific
version; the same version is mirrored in the Makefile (`GOFUMPT_VERSION ?= v0.12.0`) so
that `make fmt` and `make format-check` use a consistent version locally.
`GOLANGCI_LINT_VERSION` pins the golangci-lint binary installed by the `lint` job and
keys its analysis cache. `HELM_VERSION` is the Helm CLI that every
`azure/setup-helm` step installs (`helm-validate`, `helm-push`,
`helm-push-target-cluster` and `github-release`, and the `upgrade` job of the
reusable `.github/workflows/e2e-operator-upgrade.yaml`, which repeats the pin in its
own env). Without a version input the action installs the newest Helm release when
the job starts. Renovate bumps both copies in one pull request without automerge,
because `helm-push` runs only after a merge and no pull request run pushes a chart
with the new Helm. `tests/unit/ci/helm_wiring.bats` fails when a `setup-helm`
step passes no `version` or when the two copies disagree. The other E2E jobs use the Helm of the runner image. `setup-envtest` is installed via `@release-0.23` because the
sub-module does not publish its own release tags.

## Permissions

Top-level permissions are restricted to least privilege:

```yaml
permissions:
  contents: read
```

Jobs that need elevated access declare per-job `permissions:` blocks. A job that
calls a reusable workflow grants them there, and the called workflow declares the
same permissions at its top level; it can lower them, never raise them:

| Job | Additional Permissions | Reason |
| --- | --- | --- |
| `build-e2e-images` | `packages: write` | Push the E2E images to GHCR under run-scoped tags |
| `e2e-operator`, `e2e-operator-upgrade`, `e2e-chaos`, `e2e-chaos-random`, `e2e-prometheus`, `e2e-controlplane`, `e2e-controlplane-sso`, `e2e-autoscaling`, `e2e-external-keystone`, `e2e-multicluster`, `e2e-orders-multicluster`, `e2e-ovn-overlay`, `e2e-nova-libvirt`, `keystone-pressure`, `tempest` | `packages: read` | Pull the E2E images from GHCR |
| `report-nightly-chaos` | `issues: write`, `actions: read` | List the jobs of the nightly chaos run and file what went red on tracking issues |
| `cleanup-e2e-tags` | `packages: write` | Delete the run-scoped tags from GHCR |
| `build-and-push` | `packages: write` | Push per-platform operator image digests to GHCR |
| `merge-operator-images` | `packages: write`, `id-token: write` | Push final multi-arch operator image manifest list; sign its digest with cosign keyless signing through Sigstore OIDC |
| `helm-push` | `packages: write`, `id-token: write` | Push Helm charts to GHCR OCI registry; sign their digests with cosign keyless signing through Sigstore OIDC |
| `helm-push-target-cluster` | `packages: write`, `id-token: write` | Push the `target-cluster-access` chart to GHCR OCI registry; sign its digest with cosign keyless signing through Sigstore OIDC |
| `github-release` | `contents: write` | Create GitHub Releases |

## Job Dependency DAG

The workflow defines 44 jobs. `changes` and `test-shell` run on every event. The
gate, test and E2E jobs carry a `github.event_name == 'pull_request'` guard.
`build-e2e-images`, `e2e-chaos` and `e2e-chaos-random` also run on a `schedule` or
`workflow_dispatch` event, the nightly chaos run, and `report-nightly-chaos` runs on a `schedule` event
alone. `cleanup-e2e-tags` follows `build-e2e-images`. The publish and release jobs
run on push events only.

The figure groups the jobs into stages and draws the order of the stages. The
table lists every job with its stage and its `needs:` list, and links the
section that describes the job.

![The jobs of the CI workflow, grouped into stages. The job changes works out what a run has to do, and every job of the two events needs it. test-shell needs no job and runs on every event. On a pull request the gates come first: lint, shellcheck, test, test-integration, verify-codegen, verify-invalid-cr-fixtures and chainsaw-lint. The image build, build-e2e-images, needs each of them. The E2E fan-out needs the image build: e2e-operator, e2e-operator-upgrade, e2e-prometheus, e2e-controlplane, e2e-controlplane-sso, e2e-autoscaling, e2e-external-keystone, e2e-multicluster, e2e-orders-multicluster, e2e-ovn-overlay, e2e-nova-libvirt and keystone-pressure. e2e-chaos follows e2e-operator, the random chaos run e2e-chaos-random follows the image build, and report-nightly-chaos follows both on a schedule only. The infrastructure suites e2e-infra and e2e-bgp-fabric need only changes. tempest follows e2e-chaos and e2e-infra, and cleanup-e2e-tags runs last. No other job needs the checks format-check, feature-ids, review-markers, actionlint, zizmor, test-race, govulncheck, docs, docs-overlay and helm-validate. On a push to main or of a v* tag, build-and-push and merge-operator-images publish the operator images, helm-push and helm-push-target-cluster publish the charts, and github-release follows both for a v* tag.](../../diagrams/ci-stage-overview.svg)

| Job | Stage | `needs` |
| --- | --- | --- |
| [`changes`](#changes) | Change detection | none |
| [`lint`](#lint) | Gates | `changes` |
| [`format-check`](#format-check) | Checks | `changes` |
| [`shellcheck`](#shellcheck) | Gates | `changes` |
| [`feature-ids`](#feature-ids) | Checks | `changes` |
| [`review-markers`](#review-markers) | Checks | `changes` |
| [`test-shell`](#test-shell) | Every event | none |
| [`verify-invalid-cr-fixtures`](#verify-invalid-cr-fixtures) | Gates | `changes` |
| [`chainsaw-lint`](#chainsaw-lint) | Gates | `changes` |
| [`actionlint`](#actionlint) | Checks | `changes` |
| [`zizmor`](#zizmor) | Checks | `changes` |
| [`test`](#test) | Gates | `changes` |
| [`test-integration`](#test-integration) | Gates | `changes` |
| [`test-race`](#test-race) | Checks | `changes` |
| [`govulncheck`](#govulncheck) | Checks | `changes` |
| [`verify-codegen`](#verify-codegen) | Gates | `changes` |
| [`docs`](#docs) | Checks | `changes` |
| [`docs-overlay`](#docs-overlay) | Checks | `changes` |
| [`helm-validate`](#helm-validate) | Checks | `changes` |
| [`e2e-infra`](#e2e-infra) | Infrastructure suite | `changes` |
| [`build-e2e-images`](#build-e2e-images) | Image build | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `verify-invalid-cr-fixtures`, `chainsaw-lint` |
| [`e2e-operator`](#e2e-operator) | E2E fan-out | `changes`, `build-e2e-images` |
| [`e2e-operator-upgrade`](#e2e-operator-upgrade) | E2E fan-out | `changes`, `build-e2e-images` |
| [`e2e-chaos`](#e2e-chaos) | Chaos | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images`, `e2e-operator` |
| [`e2e-chaos-random`](#e2e-chaos-random) | Chaos | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`report-nightly-chaos`](#report-nightly-chaos) | Chaos | `changes`, `build-e2e-images`, `e2e-chaos`, `e2e-chaos-random` |
| [`e2e-prometheus`](#e2e-prometheus) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-controlplane`](#e2e-controlplane) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-controlplane-sso`](#e2e-controlplane-sso) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-autoscaling`](#e2e-autoscaling) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-external-keystone`](#e2e-external-keystone) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-multicluster`](#e2e-multicluster) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-orders-multicluster`](#e2e-orders-multicluster) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-ovn-overlay`](#e2e-ovn-overlay) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-nova-libvirt`](#e2e-nova-libvirt) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`e2e-bgp-fabric`](#e2e-bgp-fabric) | Infrastructure suite | `changes` |
| [`keystone-pressure`](#keystone-pressure) | E2E fan-out | `changes`, `lint`, `shellcheck`, `test`, `test-integration`, `verify-codegen`, `chainsaw-lint`, `build-e2e-images` |
| [`tempest`](#tempest) | Tempest | `changes`, `build-e2e-images`, `e2e-infra`, `e2e-operator`, `e2e-chaos`, `e2e-prometheus` |
| [`cleanup-e2e-tags`](#cleanup-e2e-tags) | Cleanup | `changes`, `build-e2e-images`, `e2e-operator`, `e2e-operator-upgrade`, `e2e-chaos`, `e2e-chaos-random`, `e2e-prometheus`, `e2e-controlplane`, `e2e-controlplane-sso`, `e2e-autoscaling`, `e2e-external-keystone`, `e2e-multicluster`, `e2e-orders-multicluster`, `e2e-ovn-overlay`, `e2e-nova-libvirt`, `keystone-pressure`, `tempest` |
| [`build-and-push`](#build-and-push) | Publish images | `changes` |
| [`merge-operator-images`](#merge-operator-images) | Publish images | `changes`, `build-and-push` |
| [`helm-push`](#helm-push) | Publish charts | `changes` |
| [`helm-push-target-cluster`](#helm-push-target-cluster) | Publish charts | `changes` |
| [`github-release`](#github-release) | Release | `changes`, `merge-operator-images`, `helm-push` |

`e2e-infra`, `e2e-bgp-fabric`, the jobs of the E2E fan-out, `e2e-chaos` and
`tempest` bring up a kind cluster through the `create-kind-cluster` and `setup-e2e-infra` composite
actions and dump diagnostics through `hack/ci-dump-diagnostics.sh`. They run on
the `self-hosted` runners, as do `test-integration` and `build-e2e-images`.

## Jobs

### changes

Classifies the paths an event changed and resolves them into the outputs the
other jobs read: one flag per job, the change sets `build-e2e-images` builds
from, and the matrices of the test, Tempest, publish and cleanup jobs. Every
other job except `test-shell` lists it in `needs`.

**Dependencies:** none (the job has no `needs:`)
**Condition:** none. The job has no `if:` and runs on every event that starts
the workflow: a push to `main`, a `v*` tag push, a `pull_request` event of
type `opened`, `synchronize`, `reopened` or `labeled`, and the `schedule` and
`workflow_dispatch` events of the nightly chaos run.

The job runs on `ubuntu-latest` with `timeout-minutes: 8`.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `dorny/paths-filter@v4` | Step id `filter`. Matches the changed paths against the filters of `.github/ci-filters.yaml` and writes the names of the change classes a changed path matches as the JSON array `changes`. Runs on `pull_request` and `push` events only; on the nightly chaos run its outputs are empty |
| 3 | `Resolve effective changes` | Step id `result`. Runs `hack/ci-resolve-changes.sh`. The step `env` passes the matched classes as the JSON array `MATCHED_FILTERS`, which the script reads as one `FILTER_<class>=true` per name, the pull request's label names as the JSON array `PR_LABELS`, the event as `EVENT_NAME`, `EVENT_ACTION` and `EVENT_LABEL`, and the operator lists `ALL_OPERATORS`, `SERVICE_OPERATORS` and `CANARY_OPERATOR: keystone`. The script writes `noop`, the job flags, the change sets, `tempest-services`, `test-targets`, `e2e-operators` and `e2e-operator-upgrade-operators` |
| 4 | `Generate Tempest release matrix` | Step id `tempest-matrix`. Runs `hack/ci-generate-tempest-matrix.sh` with `TEMPEST_SERVICES` set to the `tempest-services` list of step 3, joined with spaces. The script scans `releases/*/` and writes `tempest-releases` with one entry per selected service and release, plus one `keystone-upgrade` entry for the newest release when `keystone` is selected and two or more releases exist. An empty selection emits every service. The script fails when the `tests/tempest/<service>-<slug>/` directory of any service is missing for any release, whatever the selection |
| 5 | `Generate keystone-pressure release matrix` | Step id `keystone-pressure-matrix`. Runs `hack/ci-service-image-releases.sh` with `OPERATOR=keystone` and writes `keystone-pressure-releases` with one entry per release whose `releases/<release>/source-refs.yaml` carries a Keystone ref |
| 6 | `Generate cleanup package matrix` | Step id `cleanup-matrix`. Runs `hack/ci-generate-cleanup-matrix.sh`, which derives the GHCR package names from `images/*/` and from every `operators/*/` directory that holds a `go.mod`. It writes `cleanup-packages` and `cleanup-e2e-packages`. The job exports the second |
| 7 | `Shard the e2e-operator matrix` | Step id `e2e-operator-legs`. A `jq` filter turns `e2e-operators` into an `include` list and splits `nova` into two entries, `shard: "1"` and `shard: "2"`. It writes `legs` |

Step 3 has four special cases. A `labeled` event whose label is
neither a `ci:*` label nor `run-chaos` resolves to `noop=true`: every other flag
is `false`, the change sets are `[]`, and `test-targets`, `e2e-operators` and
`e2e-operator-upgrade-operators` hold the placeholder `__none__`. The `ci:full` label and a `v*` tag push force
every job flag on and select every operator. `measure-sizing` is the exception:
only the `ci:measure-sizing` label sets it. On a push to `main` the script sets
`build-e2e-images` to `false`, and `e2e-operators` holds every operator when the
`go_common` or `publish_legacy` class changed, otherwise the operators whose own
class or `image_<op>` class changed. A `schedule` or `workflow_dispatch` event
ignores every class and label: `e2e-chaos` and `build-e2e-images` are `true`,
every other flag is `false`, the change sets are `[]`, and the three matrices
hold `__none__`. That case runs last, so neither a tag ref nor the push case
undoes it.
[Change classes and labels](#change-classes-and-labels) describes the classes
and the labels.

The `outputs:` block of the job lists its keys in the order below. Step 3 writes
all of them except `e2e-operator-legs`, `tempest-releases`,
`keystone-pressure-releases` and `cleanup-e2e-packages`.

The flags come first. Each one is `true` or `false`:

| Output | Meaning |
| --- | --- |
| `noop` | `true` for a `labeled` event whose label does not steer CI. `shellcheck`, `feature-ids`, `review-markers`, `verify-invalid-cr-fixtures` and `chainsaw-lint` skip on `true` |
| `go` | Gates `lint`, `format-check`, `test`, `test-integration`, `test-race`, `govulncheck` and `verify-codegen` |
| `docs` | Gates `docs` and `docs-overlay` |
| `helm` | Gates `helm-validate` |
| `target-cluster-chart` | Gates `helm-push-target-cluster` |
| `e2e-infra` | Gates `e2e-infra` |
| `e2e-chaos` | Gates `e2e-chaos` |
| `e2e-chaos-random` | Gates `e2e-chaos-random` |
| `e2e-prometheus` | Gates `e2e-prometheus` |
| `e2e-controlplane` | Gates `e2e-controlplane` |
| `e2e-controlplane-sso` | Gates `e2e-controlplane-sso` |
| `e2e-external-keystone` | Gates `e2e-external-keystone` |
| `e2e-autoscaling` | Gates `e2e-autoscaling` |
| `e2e-multicluster` | Gates `e2e-multicluster` |
| `e2e-orders-multicluster` | Gates `e2e-orders-multicluster` |
| `e2e-ovn-overlay` | Gates `e2e-ovn-overlay` |
| `e2e-nova-libvirt` | Gates `e2e-nova-libvirt` |
| `e2e-bgp-fabric` | Gates `e2e-bgp-fabric` |
| `keystone-pressure` | Gates `keystone-pressure` |
| `e2e-operator-upgrade` | Gates `e2e-operator-upgrade` |
| `tempest` | Gates `tempest` |
| `measure-sizing` | `true` under the `ci:measure-sizing` label. `e2e-controlplane`, `e2e-controlplane-sso` and `tempest` read it for `WITH_VPA` and for their three sizing steps (see [Sizing measurement](#sizing-measurement)) |
| `actionlint` | Gates `actionlint` and `zizmor` |

The change sets and the build flags follow. `build-e2e-images` passes the first
four to `hack/ci-resolve-e2e-images.sh`:

| Output | Meaning |
| --- | --- |
| `changed-operators` | JSON array of the operators whose Go code is affected. A `Makefile` change adds the canary operator. Passed as `CHANGED_OPERATORS` |
| `changed-services` | JSON array of the operators whose service image sources changed. Passed as `CHANGED_SERVICES` |
| `changed-tempest` | `true` when the `image_tempest` or `images_base` class changed. Passed as `CHANGED_TEMPEST` |
| `changed-proxy` | `true` when the `image_proxy` class changed. Passed as `CHANGED_PROXY` |
| `changed-ovn` | `true` when the `image_ovn` class changed: the ovn and backup-shifter image sources, `flake.nix`, `flake.lock`, `nix/lib/**` or `hack/ci-nix-build-e2e-images.sh`. Passed as `CHANGED_OVN` |
| `changed-libvirt` | `true` when the `image_libvirt` class changed: the libvirt image sources, `nix/pkgs/libvirt.nix`, `flake.nix`, `flake.lock`, `nix/lib/**` or `hack/ci-nix-build-e2e-images.sh`. Passed as `CHANGED_LIBVIRT` |
| `build-e2e-images` | `true` when `has-e2e-operators`, `tempest`, `keystone-pressure` or an `e2e-*` flag other than `e2e-infra` is `true`. Gates `build-e2e-images` |
| `has-e2e-operators` | `true` when `e2e-operators` holds at least one operator. Gates `e2e-operator`, `build-and-push` and `helm-push` |

The matrices come last:

| Output | Meaning |
| --- | --- |
| `e2e-operators` | `{"operator":[...]}`. The matrix of `merge-operator-images` and `helm-push` and the `operator` dimension of `build-and-push`. `github-release` loops over it to package the charts |
| `e2e-operator-legs` | Written by step 7: the operators of `e2e-operators` as `include` entries, with `nova` split into shards `1` and `2`. The matrix of `e2e-operator` |
| `e2e-operator-upgrade-operators` | `{"operator":[...]}` in `ALL_OPERATORS` order: every operator whose Go code is affected (`go_common` included) or whose `tests_operator_upgrade_<op>` class changed, every operator when `tests_operator_upgrade` changed or under `ci:full` and a `v*` tag, the `__none__` placeholder when none. The matrix `e2e-operator-upgrade` passes to the reusable workflow; the `e2e-operator-upgrade` flag is `true` when it names an operator |
| `test-targets` | `{"target":[...]}` with `common` and operator names. The matrix of `test` and `test-integration` |
| `tempest-releases` | Written by step 4: `{"include":[...]}` with one entry per service and release, plus one `keystone-upgrade` entry for the newest release when `keystone` is selected and two or more releases exist. The matrix of `tempest` |
| `keystone-pressure-releases` | Written by step 5: `{"release":[...]}` with the releases that ship a Keystone image. The matrix of `keystone-pressure` |
| `cleanup-e2e-packages` | Written by step 6: JSON array of the GHCR packages that may receive run-scoped tags, every published package. The `package` matrix of `cleanup-e2e-tags` |

### lint

Runs golangci-lint using the project's `.golangci.yml` configuration.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `actions/cache@v6` | Persists the golangci-lint analysis cache, keyed on the Go and golangci-lint versions |
| 4 | `golangci/golangci-lint-action@v9` | Installs golangci-lint binary (`install-only: true`); version pinned via `GOLANGCI_LINT_VERSION` (`v2.14.0`) |
| 5 | `make lint` | Runs golangci-lint per module via the Makefile |

The `golangci-lint-action@v9` step is used with `install-only: true`, which installs the
pinned golangci-lint binary (and caches it) without running lint. The actual linting is
delegated to `make lint`, which `cd`s into each module directory and runs
`golangci-lint run ./...` — a necessary pattern for Go multi-module workspaces. The
`actions/setup-go@v7` step is required because `install-only` mode does not set up Go
internally.

**Enabled linters** (12 total, configured in `.golangci.yml`):

| Linter | Category | Description |
| --- | --- | --- |
| `errcheck` | correctness | Checks for unchecked errors in Go code |
| `gocritic` | style | Provides diagnostics for bugs, performance, and style issues |
| `govet` | correctness | Reports suspicious constructs, roughly equivalent to `go vet` |
| `ineffassign` | correctness | Detects assignments to existing variables that are never used |
| `staticcheck` | correctness | Comprehensive static analysis rules from the staticcheck suite |
| `unused` | correctness | Checks for unused constants, variables, functions, and types |
| `bodyclose` | resource-leak | Checks whether HTTP response bodies are closed successfully |
| `errorlint` | correctness | Validates Go 1.13+ error wrapping patterns (`%w`, `errors.Is`, `errors.As`) |
| `exhaustive` | correctness | Checks exhaustiveness of enum switch statements |
| `gosec` | security | Inspects source code for security problems (hardcoded credentials, weak crypto, unsafe operations) |
| `nilerr` | correctness | Finds code that returns nil even after checking that an error is not nil |
| `noctx` | correctness | Detects HTTP requests and TLS dials missing `context.Context` propagation |

Generated code matching `zz_generated.*.go` is excluded from all lint checks via the
`exclusions.paths` configuration.

### format-check

Verifies all Go files conform to gofumpt formatting. gofumpt is a strict superset
of gofmt — it applies all standard gofmt rules plus additional formatting conventions for
consistency. Detects non-conforming files and prints a unified diff showing the required
changes, so developers can identify and fix formatting issues without guessing.

Only git-tracked Go files are checked (`git ls-files '*.go'`) to avoid unexpected failures
on generated, vendored, or tooling code that may not follow gofumpt conventions.

The same version and check logic are available locally via the Makefile: `make install-gofumpt`
installs the pinned version, `make format-check` mirrors the CI check, and `make fmt` applies
formatting to all tracked Go files. The Makefile targets use `xargs` without the `-r` flag
(unlike CI) for macOS portability — BSD `xargs` does not support `-r`. This is safe because
the repository always contains tracked `.go` files.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && needs.changes.outputs.go == 'true'`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `go install "mvdan.cc/gofumpt@${GOFUMPT_VERSION}"` | Installs gofumpt at the pinned version (`v0.12.0`), unless the `actions/cache@v6` step that runs before it restored the binary |
| 4 | `git ls-files '*.go' \| xargs -r gofumpt -l` | Lists non-conforming tracked Go files; on failure, prints unified diff and exits 1 |

The check uses `git ls-files '*.go' | xargs -r gofumpt -l` to collect non-conforming files
from tracked sources only. If any are found, their paths are printed along with a unified
diff (`gofumpt -d`), and the job exits 1. The `-r` flag prevents `xargs` from running
`gofumpt` when no Go files are piped (GNU coreutils, available on `ubuntu-latest`).

Timeout: 8 minutes.

### shellcheck

Validates shell scripts with shellcheck to catch scripting issues early.
The shellcheck binary is pre-installed on `ubuntu-latest` runners.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `make shellcheck` | Runs `shellcheck --severity=warning` over `hack/*.sh`, the operator rotation scripts (`operators/*/internal/controller/scripts/*.sh`), the BGP fabric lab (`tests/lab/bgp-fabric/`), the fixture scripts of the BGP fabric suite (`tests/e2e-bgp-fabric/*/*.sh`) and those of the OVN overlay suites (`tests/e2e-ovn-overlay/*/*.sh`) |

Timeout: 8 minutes.

### feature-ids

Verifies the whole tracked tree (code, tests, CI, scripts, docs) is free of internal
feature/requirement IDs. Runs on every pull request except a no-op label run — not
path-filtered — so a stray ID added anywhere is caught. This job folds in the former
docs-only check.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `make check-feature-ids` | Greps the tracked tree for internal feature/requirement ID patterns and fails on any hit |

Timeout: 8 minutes.

### review-markers

Verifies that no new unresolved reviewer marker enters the tracked tree. A
reviewer marker is a review question that was committed in place of its answer,
such as a comment that starts with `Reviewer: please …`. The job tolerates the
markers the tree already carries through the per-file baseline in
`scripts/review-markers-baseline.txt`, and it fails only when a file holds more
markers than its baseline count. No path filter applies.

**Dependencies:** `needs: [changes]`
**Condition:** Runs on `pull_request` events when the `noop` output of `changes`
is not `true`.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `make check-review-markers` | Runs `scripts/check-no-review-markers.sh`, which counts the lines that match `please[[:space:]]+verify` (case-insensitive) in each git-tracked file and compares each count with the file's baseline entry |

The script takes its file list from `git ls-files`, so git-ignored build output
is out of scope. It also skips `.planwerk/`, `.claude/`, a path named
`architecture`, the script and the baseline file themselves, and the lockfiles
`go.sum`, `go.work.sum`, `package-lock.json` and `Chart.lock`.

A file with more matches than its baseline entry fails the job with exit code 1,
and so does a file with matches and no entry. The script prints each match as
`file:line:match`. A file with fewer matches than its entry only produces an
`info:` line that asks to tighten the baseline with
`scripts/check-no-review-markers.sh --update-baseline`. Exit code 2 means the
script ran outside a git work tree or the baseline file is missing. The scan
works line by line, so it misses a marker whose two words sit on different
lines.

Runs on `ubuntu-latest`. Timeout: 8 minutes.

### verify-invalid-cr-fixtures

Enforces the canonical-scaffold contract for the invalid-CR Chainsaw fixtures.
Runs `_generate.py --check` (drift mode) and the `test_generate.py` unit suite
(FIXTURES count + `chainsaw-test.yaml` cross-reference) so a hand-edit to any
`02-…/03-…/…/12-*.yaml` fixture, or a rename or removal that desynchronises FIXTURES
from `chainsaw-test.yaml`, fails the build before the heavy cluster-bound `e2e-operator`
job runs. Not path-filtered because the check is sub-second and `python3` is
preinstalled on `ubuntu-latest` runners.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `make verify-invalid-cr-fixtures` | Runs `_generate.py --check` and `test_generate.py` |

Timeout: 8 minutes.

### chainsaw-lint

Schema-lints every Chainsaw test (`tests/**/chainsaw-test.yaml`) and configuration
(`tests/{e2e,e2e-chaos}/chainsaw-config.yaml`) via `chainsaw lint` so typos, removed
fields, or schema drift after a chainsaw version bump fail fast — before the
cluster-bound `e2e-operator` and `e2e-chaos` jobs spin up a kind cluster. Not
path-filtered because no cluster is needed: chainsaw is restored from the shared
testdeps cache via the `setup-test-deps` composite action, the same one consumed
internally by `setup-e2e-infra`. A schema break therefore surfaces in `needs.*.result`
for both `build-e2e-images` and `e2e-chaos`.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `./.github/actions/setup-test-deps` | Restores the testdeps cache and runs `make install-test-deps` (puts `chainsaw` on `PATH`) |
| 3 | `make chainsaw-lint` | Runs `chainsaw lint test -f` and `chainsaw lint configuration -f` over every matching file under `tests/` |

Timeout: 8 minutes.

### actionlint

Static-lints every workflow file. actionlint resolves the expression contexts, so
a `needs.changes.outputs.<name>` that no job exports is caught here instead of
evaluating to the empty string and leaving a job unscheduled for good. It also
runs shellcheck over every `run:` script.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && needs.changes.outputs.actionlint == 'true'`
**Path filter:** `.github/**`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | Install actionlint | Downloads the pinned release, verifies `ACTIONLINT_SHA256` with `sha256sum --check --strict`, installs to `/usr/local/bin` |
| 3 | `actionlint -no-color` | Lints every workflow under `.github/workflows/` |

The binary is pinned and checksummed the way `verify-container-images.yaml`
installs `yq`. Renovate bumps `ACTIONLINT_VERSION`; the checksum then fails until
it is updated alongside, which is the intended signal.

actionlint validates `runs-on:` against the labels GitHub itself provides plus
the built-in `self-hosted`. The workflows use only those, so no
`.github/actionlint.yaml` exists; a custom runner pool would have to be declared
there first or the lint fails on a runner that exists.

Three `run:` scripts carry inline `# shellcheck disable=` directives for
deliberate word splitting: the release-list loops in `e2e-operator` (SC2086), the
digest expansion in `merge-operator-images` (SC2012, SC2046), and the version
appends in `build-images.yaml` (SC2129).

Timeout: 8 minutes.

### zizmor

Audits every workflow and composite action under `.github/` with
[zizmor](https://docs.zizmor.sh/audits/), beside the correctness checks of
`actionlint`: template expansions in scripts, persisted checkout credentials,
write permissions, dangerous triggers and cache poisoning, among others. The audit
runs offline, so the gate depends on the tree alone, and a finding of any severity
fails the job.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && needs.changes.outputs.actionlint == 'true'`
**Path filter:** `.github/**`
**Permissions:** `contents: read`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | Install zizmor | Downloads the pinned release with `curl -fsSL`, verifies `ZIZMOR_SHA256` with `sha256sum --check --strict` before it unpacks the archive, installs to `/usr/local/bin`. A failed download or a wrong checksum ends the step with exit code 1 and installs nothing |
| 3 | `zizmor --offline .github` | Audits every workflow and action; exits 0 only without a finding |

`.github/zizmor.yml` accepts four finding classes, each under a comment with its
reason: it disables `self-repository` and ignores `cache-poisoning` and
`superfluous-actions` in `ci.yaml` and `dangerous-triggers` in
`operator-upgrade.yaml`. zizmor reads no ignore from that file for a composite
action, so the one finding accepted there, `github-env` in `setup-test-deps`, is
accepted inline, as `run: | # zizmor: ignore[github-env]` followed by the reason.
The table under [Workflow linting](ci-security.md#workflow-linting) gives each
accepted finding with its reason and the change that reopens it.

The binary is pinned and checksummed like `actionlint`. Renovate bumps
`ZIZMOR_VERSION`; the checksum then fails until `ZIZMOR_SHA256` is updated with
it. A new zizmor release can add an audit, so such a bump also waits for the
workflows to pass the new audit.

Timeout: 8 minutes.

### test-shell

Runs every shell unit test under `tests/unit/`, found by discovery: each `*.bats` file,
whose every `@test` is one bats test. A `.sh` file under `tests/unit/` fails the run
before any test runs. [Shell Unit Tests](../../contributing/shell-unit-tests.md)
describes how a test is written. bats runs the tests on as many workers as the runner
has CPUs (`nproc`). A green test prints one `ok` line with its run time. A red test
prints its `not ok` line followed by its output, and a red run ends with the list of
failed tests on stderr. The JUnit report
`_output/test-shell/report.xml` holds one `testsuite` per file and one test case per
test; the job keeps it as the artifact `test-shell-junit-report` for 14 days, after a
red or timed-out run too.

A full run also fails on a shell script that no test runs. The runner traces every Bash
the tests start and compares the scripts that ran with the `*.sh` files of the
repository outside the test code. A script that no unit test can run has an entry with a
reason in `tests/unit/not-executed.txt`. Without a finding, the run ends with the counts on
stderr and writes the scripts that ran to `_output/test-shell/executed.txt`.
[Every script runs in a test](../../contributing/shell-unit-tests.md#every-script-runs-in-a-test)
lists each finding and what to do about it. The job sets `TEST_SHELL_EXECUTED=require`,
so a runner on which the check cannot run fails the job. A test that skips runs no
script, which is why every tool a test requires has to be on the runner.

The job carries no event guard, so it runs on pull requests, on the push
runs for `main` and `v*` tags, and on the nightly chaos run: a breakage that lands
on `main` fails main's own run.
Tests read repo files only (no cluster, no untrusted input). Tests that depend on `yq` or `kustomize` are written to
skip gracefully when those tools are missing; the job installs `kustomize` explicitly so
the deploy/ overlay assertions run their full check set (`yq` is preinstalled on
ubuntu-latest).

`make test-shell` installs bats with `make install-bats`, at the commit the
`BATS_VERSION` and `BATS_COMMIT` pin of the `Makefile` names, and beside it the three
libraries every native file loads: bats-support, bats-assert and bats-file, each at the
commit of its `BATS_SUPPORT_*`, `BATS_ASSERT_*` or `BATS_FILE_*` pin. GNU parallel and `flock`,
which bats needs for more than one worker, come from the runner image. The job sets
`TEST_SHELL_JOBS`, so a runner image without them fails the job instead of running the
suite serially.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | Install kustomize | Downloads the pinned kustomize binary into `/usr/local/bin` |
| 3 | `TEST_SHELL_JOBS="$(nproc)" TEST_SHELL_EXECUTED=require make test-shell` | Installs the pinned bats and its three libraries, runs every test of each `tests/unit/**/*.bats`, one worker per CPU, and fails on a shell script that no test runs |
| 4 | `actions/upload-artifact@v7.0.2` | Uploads `report.xml` as `test-shell-junit-report` under `if: always()` (SHA-pinned, 14-day retention) |

A local `make test-shell` reads five variables. Without GNU parallel or `flock` the run
is serial and says so on stderr; a `TEST_SHELL_JOBS` above 1 fails the run instead. The
first run on a machine without an install fetches bats and its libraries from GitHub,
and `make install-bats` does that step alone.

| Variable | Default | Example |
| --- | --- | --- |
| `TEST_SHELL_FILTER` | every file | `make test-shell TEST_SHELL_FILTER=renovate/` runs the files whose path matches the extended regular expression |
| `TEST_SHELL_NAME` | every test | `make test-shell TEST_SHELL_NAME='on.push still covers'` runs the tests whose name matches |
| `TEST_SHELL_JOBS` | the number of online CPUs | `make test-shell TEST_SHELL_JOBS=1` runs one test at a time |
| `TEST_SHELL_REPORT_DIR` | `_output/test-shell` | `make test-shell TEST_SHELL_REPORT_DIR=/tmp/report` writes `report.xml` and `executed.txt` to `/tmp/report` |
| `TEST_SHELL_EXECUTED` | `auto` | `make test-shell TEST_SHELL_EXECUTED=off` leaves out the check for scripts that no test runs; `auto` skips it with a notice when it cannot run, such as on a filtered run, and `require` fails the run instead |

Timeout: 15 minutes. The serial run took 9 to 13 minutes. With one worker per CPU, the
job takes 8 to 9 minutes, a cold `npx` download of `renovate-config-validator` included.
`hack/test-shell.sh` starts the slowest files first, so that no long file runs alone at
the end.

### test

Runs unit tests with a matrix strategy resolved per pull request out of
`[common, keystone, c5c3, horizon, glance, placement, barbican, ovn, neutron, cinder, nova]`.
Each matrix leg tests a single target — either `internal/common` or one operator — producing
a single coverage profile uploaded to Codecov under a dedicated flag.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `make test-common` or `make test-operator` | Runs unit tests for the matrix target |
| 4 | `codecov/codecov-action@v7` | Uploads coverage profile with target-specific flag |

**Matrix strategy:**

```yaml
strategy:
  fail-fast: false
  matrix: ${{ fromJson(needs.changes.outputs.test-targets) }}
```

The resolver builds that list: `common` when shared Go code or the `Makefile`
changed, plus every operator whose own code changed. A pull request touching one
operator runs one leg.

The `common` leg runs `make test-common` (producing `cover-unit-common.out`). Operator legs
run `make test-operator OPERATOR=<target>` (producing `cover-unit-<operator>.out`). This
deduplicates common coverage into a single leg instead of uploading it under each operator
flag.

**Coverage upload:**

```yaml
files: cover-unit-${{ matrix.target }}.out
flags: unit-${{ matrix.target }}
```

The `if: always()` condition ensures coverage is uploaded even when tests fail, so partial
coverage data is not lost.

Fuzz targets. The Go fuzz targets (`func Fuzz*` in any `*_fuzz_test.go` file under
`internal/` or `operators/`) run in seed-only mode in this job, in
`test-race` and under `make test`: `go test` without `-fuzz` runs each target once per
seed, so the targets stay compiled and green on every pull request. `make fuzz FUZZ_TIME=10m`
runs each target for the budget instead, one `go test -fuzz` invocation per target, and
stops at the first failure. No workflow schedules such a long run. `go test` writes a crasher
to `testdata/fuzz/<FuzzName>/` beside the package; fix the cause and commit that file as a
regression seed.

### test-integration

Runs envtest-based integration tests with a matrix strategy resolved per pull
request out of `[common, keystone, c5c3, horizon, glance, placement, barbican, ovn, neutron, cinder, nova]`
and coverage uploaded to Codecov. Requires `setup-envtest` to
download kubebuilder assets (kube-apiserver, etcd) for the test API server.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && github.event.pull_request.head.repo.fork != true && needs.changes.outputs.go == 'true'`.
The job runs on a self-hosted runner, so a fork's pull request skips it (see
[CI Security Model](ci-security.md#fork-pull-requests)); its Codecov status then
counts the unit flags alone.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `go install setup-envtest@release-0.23` | Installs envtest asset downloader (pinned to release branch) |
| 4 | `make test-integration-common` or `make test-integration` | Runs integration tests for the matrix target |
| 5 | `codecov/codecov-action@v7` | Uploads coverage with `integration-<target>` flag |

**Matrix strategy:**

```yaml
strategy:
  fail-fast: false
  matrix: ${{ fromJson(needs.changes.outputs.test-targets) }}
```

The resolver builds that list: `common` when shared Go code or the `Makefile`
changed, plus every operator whose own code changed. A pull request touching one
operator runs one leg.

The `common` leg runs `make test-integration-common` (producing
`cover-integration-common.out`), which tests `./internal/common/...` with
`-tags=integration`. Operator legs run `make test-integration OPERATOR=<target>` (producing
`cover-integration-<operator>.out`). Both targets set `KUBEBUILDER_ASSETS` via
`$(SETUP_ENVTEST) use <pinned-k8s-version> -p path`.

Timeout: 35 minutes (longer than unit tests to account for envtest startup).

### test-race

Runs all Go unit tests with the race detector enabled to catch data races in concurrent
operator code — reconcilers, watches, informer caches. Separate from the main
`test` job because the race detector adds 2–5x overhead. Uses `-count=1` to disable test
caching, since race conditions are non-deterministic and cached results could mask real
races.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && needs.changes.outputs.go == 'true'`
**Path filter:** Go source files (same filter as `test` and `test-integration`)

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `make test-race RACE_FLAGS="-count=1"` | Delegates to the Makefile so the module list stays in sync |

CI delegates to `make test-race` so the list of modules under race testing is defined in one
place (the Makefile's `OPERATORS` variable and `internal/common`). `RACE_FLAGS="-count=1"`
disables test caching — race conditions are non-deterministic, so cached results could mask
real races. No `continue-on-error` or `if: always()` — a detected data race fails the job
immediately.

This job runs independently and does **not** appear in any other job's `needs:` array. It is
not on the critical path for E2E or publish jobs, so race detector overhead does not slow
down the primary feedback loop. The corresponding local command is `make test-race`
(which omits `-count=1` via the default empty `RACE_FLAGS` for developer convenience).

Timeout: 30 minutes (accommodates 2–5x race detector overhead).

### govulncheck

Scans all Go modules for reachable vulnerabilities using govulncheck, the official Go
vulnerability scanner maintained by the Go team. Unlike dependency-list scanners,
govulncheck analyses call graphs to detect only vulnerabilities in code paths that are
actually reachable — reducing false positives. Catches supply-chain vulnerabilities at the
PR stage, before container images are built.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && needs.changes.outputs.go == 'true'`
**Path filter:** Go source files (same filter as `test`, `test-integration`, and `test-race`)

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `go install golang.org/x/vuln/cmd/govulncheck@latest` | Installs the latest govulncheck binary |
| 4 | `make govulncheck` | Delegates to `hack/ci-govulncheck.sh`, which scans `internal/common` and all `$(OPERATORS)` modules with an explicit allowlist |

govulncheck uses `@latest` intentionally — unlike other pinned tools (controller-gen,
gofumpt), pinning govulncheck to an old version defeats the purpose of vulnerability
scanning because the vulnerability database is updated frequently. This is a deliberate
deviation from the general pinning policy, justified by the security tool's nature.

The CI step delegates to `make govulncheck`, which runs `hack/ci-govulncheck.sh` over
`internal/common` and each operator in the `$(OPERATORS)` Makefile variable. govulncheck
has no native suppression flag, so the wrapper runs it in JSON mode per module, keeps
only the *reachable* symbol-level findings (the ones that fail the default text report),
and drops any whose advisory ID appears in the script's `ALLOWLIST` map. The build fails
if, and only if, a reachable finding survives the allowlist — matching govulncheck's
normal failure semantics while letting the project ride out advisories that have no fix
and no real exposure. Every allowlist entry carries a one-line justification, and if an
allowlisted advisory is no longer reported, the wrapper prints a notice so the stale
entry can be removed. Dependencies with known CVEs whose vulnerable functions are not
called in project code are reported as informational but do not fail the job.

This job runs independently and does **not** appear in any other job's `needs:` array. It
is not on the critical path for E2E or publish jobs, matching the `test-race` pattern.
When a new Go module is added to `go.work`, the `OPERATORS` variable in the Makefile must
be updated with the new module name. `tests/unit/hack/govulncheck_modules.bats`
fails when `go.work`, the Makefile and the `operators/*/go.mod` files name different
modules, and `make test-shell` runs it on every pull request and every push to `main`.

Timeout: 15 minutes.

### verify-codegen

Verifies that generated code (CRD, webhook and RBAC manifests, deepcopy
functions, the chart RBAC rules templates) is committed and up-to-date, and that
every workspace member's `go.mod`/`go.sum` is tidy. This is a gate job — it blocks merge alongside `lint`,
`test`, and `shellcheck`.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `make verify-go-tidy` | Fails if any module's `go.mod`/`go.sum` differs from what `go mod tidy` would write |
| 4 | `make nix-lock-check-operators` | Fails, without Nix, if an `operators/<op>/vendor.json` is missing or no longer matches the `go.mod` and `go.sum` files it derives from ([Operator images](./nix-image-build.md#operator-images)) |
| 5 | `go install "controller-gen@${CONTROLLER_GEN_VERSION}"` | Installs the pinned code generator |
| 6 | `make manifests && make generate` | Regenerates CRD, webhook and RBAC (`config/rbac/role.yaml`) manifests and deepcopy functions |
| 7 | `make verify-crd-sync` | Verifies Helm chart CRD copies match controller-gen output |
| 8 | `make verify-helm-rbac` | Verifies each chart's `templates/_rbac-rules.tpl` matches the regenerated `config/rbac/role.yaml` |
| 9 | `git diff --exit-code` | Fails if any files changed (stale generated code) |

When the diff check fails, the job produces a GitHub Actions `::error::` annotation with
instructions to run `make manifests && make generate` locally and commit the result.

### docs

Builds the VitePress documentation site to catch broken links and build errors.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && needs.changes.outputs.docs == 'true'`
**Path filter:** `docs/**`, `package.json`, `package-lock.json`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Full history (`fetch-depth: 0`) for git-based features |
| 2 | `actions/setup-node@v7` | Node.js 24, npm cache enabled |
| 3 | `npm ci` | Installs dependencies from lockfile |
| 4 | `npm run docs:build` | Builds the documentation site |

### docs-overlay

Builds cobaltcore.dev with the docs of the pull request. cobaltcore.dev builds
its OpenStack section from these docs (see
[Publishing to cobaltcore.dev](../../contributing/publishing-to-cobaltcore-dev.md)),
so a change that builds in [`docs`](#docs) can still break that build. The job
does not block a merge (`continue-on-error: true`), because it builds the
default branch of cobaltcore-dev/docs.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && needs.changes.outputs.docs == 'true'`
**Path filter:** `docs/**`, `package.json`, `package-lock.json`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | cobaltcore-dev/docs into `site/`, without persisting the token |
| 2 | Check for `docs/.vitepress/overlay.ts` | Without the file cobaltcore-dev/docs does not render these docs: the step prints a `::notice::`, and the steps after it are skipped |
| 3 | `actions/checkout@v7` | The pull request into `site/docs/_upstream/cobaltcore/`, sparse (`docs`, `tests`, `deploy`), without persisting the token |
| 4 | `actions/setup-node@v7` | Node.js 24, npm cache keyed on `site/package-lock.json` |
| 5 | `npm ci` | Installs the dependencies of cobaltcore-dev/docs |
| 6 | `npm run docs:build` | Builds cobaltcore.dev; a dead link fails the step |

### helm-validate

Validates Helm chart structure, template rendering, and unit tests for every
operator chart and the operator-library testbed without requiring a cluster.
Verifies the generated `values.schema.json` and `_rbac-rules.tpl` files are in
sync with their sources, vendors the shared `operator-library` subchart, then
runs `helm lint`, `helm template` with eight value override scenarios, and
`helm unittest` for each chart to catch regressions at PR time. It then renders
every operator chart with the `values.yaml` of its released chart, the highest
tag under `oci://ghcr.io/c5c3/charts` pulled without a login, and fails when
the chart rejects a key; `hack/helm-removed-values.yaml` waives an intended
removal (see [Released values](../backend/helm-values-schema.md#released-values)).
The chart list is the `operators/*/helm/*-operator` and
`operators/*/helm/*-testbed` globs, so a new operator chart in that layout is
validated without editing the job.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && needs.changes.outputs.helm == 'true'`
**Path filter:** `operators/*/helm/**`, `deploy/bases/target-cluster-access/**`, `hack/gen-helm-values-schema.py`, `hack/gen-helm-rbac-rules.py`, `hack/verify-helm-released-values.sh`, `hack/helm-removed-values.yaml`, `Makefile` (forced `true` on `v*` tag pushes)

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `azure/setup-helm@v5` | Installs Helm CLI `HELM_VERSION` (SHA-pinned) |
| 3 | `helm plugin install helm-unittest` | Installs helm-unittest plugin (pinned to `v1.0.3`) |
| 4 | `make verify-helm-schema` | Fails if any chart's `values.schema.json` has drifted from the shared generator |
| 5 | `make verify-helm-rbac` | Fails if any chart's `templates/_rbac-rules.tpl` or `templates/_webhook-rbac-rules.tpl` has drifted from its committed `config/rbac/role.yaml`, or if a webhook rule grants a read the manager rules do not |
| 6 | `make helm-deps` | Vendors the `operator-library` subchart into each consumer chart's `charts/` |
| 7 | `helm lint` | Validates chart structure and syntax for every chart |
| 8 | `helm template` (8 scenarios) | Renders each chart with value overrides to catch broken conditionals and invalid YAML |
| 9 | `helm unittest` | Runs the unit test suites under each chart's `tests/` directory |
| 10 | `make verify-helm-released-values` | Renders every operator chart with the `values.yaml` of its released chart from `oci://ghcr.io/c5c3/charts` and fails when the chart rejects them; `hack/helm-removed-values.yaml` waives an intended removal |
| 11 | Validate target-cluster-access chart | Runs `helm lint`, `helm template` (3 scenarios) and `helm unittest` on `deploy/bases/target-cluster-access` |

**Template scenarios (step 8), run against each chart:**

| Scenario | Values | Purpose |
| --- | --- | --- |
| 1 — default values | (none) | Validates baseline rendering with chart defaults |
| 2 — webhook disabled | `webhook.enabled=false` | Validates conditional exclusion of webhook resources |
| 3 — external service account | `serviceAccount.create=false`, `serviceAccount.name=existing-sa` | Validates ServiceAccount conditional logic |
| 4 — custom resources | `resources.limits.cpu=100m`, `resources.limits.memory=64Mi` | Validates resource override wiring |
| 5 — namespace-scoped RBAC | `rbac.namespaceScoped=true`, `webhook.enabled=false` | Validates Role/RoleBinding rendering instead of ClusterRole/ClusterRoleBinding. A chart that refuses the mode by design (ovn-operator, neutron-operator, c5c3-operator) fails the render with the documented `is not supported by <chart>` message, which the job accepts; any other failure fails the job |
| 6 — node placement | `priorityClassName=cobaltcore-platform`, `nodeSelector.role=platform`, one `tolerations` entry | Validates that the generated schema admits the placement keys and that they render |
| 7 — standalone webhook | `webhook.standalone=true` | Validates the standalone webhook release: the ClusterRole names no `secrets`, and the Deployment args carry `--enable-controllers=false` and no `--leader-elect` |
| 8 — disruption budget | `podDisruptionBudget.maxUnavailable=1`; `podDisruptionBudget.minAvailable=1`; `podDisruptionBudget.minAvailable=1` and `podDisruptionBudget.maxUnavailable=2` with `--skip-schema-validation`; `podDisruptionBudget.enabled=false` | Validates that the chart's `values.yaml` leaves both counts unset, so each count alone passes the schema and renders without the other; that `maxUnavailable` wins over `minAvailable` when the schema is skipped; and that `enabled=false` renders no PodDisruptionBudget |

**Unit test suites (step 9):** the shared templates are tested once, in the
operator-library testbed (`operators/shared/helm/operator-library-testbed/tests/`);
each operator chart's own `tests/` suites cover what that chart adds.

| Chart | Test File | Key Assertions |
| --- | --- | --- |
| testbed | `deployment_test.yaml` | Image, replicas, resources, `nodeSelector`/`tolerations`/`priorityClassName`, securityContext, probes, args (including the `webhook.standalone` args), `extraArgs`/`extraEnv`, conditional webhook volume mount, `extraVolumes`/`extraVolumeMounts` after it |
| testbed | `networkpolicy_test.yaml`, `certificate_test.yaml`, `service_test.yaml`, `serviceaccount_test.yaml`, `clusterrolebinding_test.yaml`, `rolebinding_test.yaml`, `pdb_test.yaml`, `servicemonitor_test.yaml`, `release_namespace_test.yaml` | The shared manifests, their conditionals and the release-namespace threading |
| testbed | `clusterrole_test.yaml`, `role_test.yaml` | The shared RBAC templates: rendering per scope, the webhook rule set under `webhook.standalone`, the webhook guard, the hook-less default |
| testbed | `schema_validation_test.yaml` | The shared values schema: type, enum, range, quantity and conditional constraints, including the `webhook.standalone` rule |
| operator | `clusterrole_test.yaml`, `role_test.yaml` | Wiring of the generated rules, the grants whose restriction is deliberate, the webhook rule set and its rule count under `webhook.standalone`, a chart's refusal of namespace-scoped mode |
| operator | `deployment_test.yaml` | The chart's image default and what the chart adds through its hooks (keystone federation flag, c5c3 barbican-operator identity) |
| operator | `webhook_test.yaml` | Mutating/Validating configs for the chart's CR kinds when enabled, absent when disabled |
| operator | `schema_validation_test.yaml` | The chart ships an enforced schema; the keys its `values.schema.extras.json` adds |

Timeout: 15 minutes.

### e2e-infra

End-to-end infrastructure deployment and Chainsaw test. Deploys the full
infrastructure stack (Flux, cert-manager, MariaDB, ESO, OpenBao) to a kind cluster and
validates health of all operators, CRs, and ExternalSecrets.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'pull_request' && github.event.pull_request.head.repo.fork != true && needs.changes.outputs.e2e-infra == 'true'`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `create-kind-cluster` composite action | Clears any cluster a cancelled job left on the runner, then creates the kind cluster (`cobaltcore`) at the kind of `hack/install-test-deps.sh` |
| 4 | `setup-e2e-infra` composite action | Installs Flux CLI, test deps, and deploys infra stack |
| 5 | `chainsaw test` | Runs E2E tests from `tests/e2e/infrastructure/` |
| 6 | `make deploy-infra` (re-run) | Unchanged-parameter re-run (no `SKIP_KIND_CREATE`) — exercises the script's existing-cluster detection |
| 7 | `chainsaw test --report-name chainsaw-report-rerun` | Re-runs the full infrastructure suite to prove the healthy stack is left unchanged |
| 8 | `make deploy-infra` with `WITH_METRICS_SERVER=true` and `WITH_NFS=true` | Additive re-run — the script's Phase-3 wait gates the new metrics-server and `csi-driver-nfs` HelmReleases on Ready, and its Step-3 rollout wait gates `Deployment/nfs-server` |
| 9 | `kubectl get deployment nfs-server -n openstack` + `kubectl get helmrelease csi-driver-nfs -n kube-system` | Asserts the additive `WITH_NFS` opt-in landed. nfs-health *skips* when the server is absent, so without this step dropping `WITH_NFS: "true"` from step 8 would leave the job green with the NFS stack untested |
| 10 | `chainsaw test --report-name chainsaw-report-additive` | Scoped run over infra-stack-health, garage-health, flux-web-health, no-prometheus-when-disabled, openbao-instance, and nfs-health; the metrics-server and NFS absence suites are excluded |
| 11 | `hack/ci-dump-diagnostics.sh` (always) | Dumps HelmReleases, pods, node pressure (capacity and allocated requests, containers with restarts and their last termination reason, per-pod memory working set, kernel OOM lines from the kind node), events, Flux logs |
| 12 | Upload JUnit report | Uploads test results as artifact (14-day retention) |
| 13 | `hack/ci-delete-kind-cluster.sh` (always) | Deletes the kind cluster; a cluster that survives is a warning, never a job failure |

Timeout: 50 minutes.

The two re-run legs (steps 6–10) lock the `make deploy-infra` idempotency
contract: the unchanged-parameter re-run must converge against the provisioned
cluster, and the additive re-run must install only the newly enabled
components while leaving the base stack untouched. Both opt-ins ride that one
additive run: `make deploy-infra` is convergent, so a separate `WITH_NFS` leg
would repeat the whole base install for one `kubectl apply -k deploy/overlays/kind/nfs`
and one extra name on the HelmRelease wait list.

### build-e2e-images

Centralised image build for E2E test jobs. Builds the images whose sources the pull
request changed, pushes them to GHCR under run-scoped tags
(`e2e-${run_id}-<orig_tag>`), and resolves the rest to the digests `main` published.
The `tempest` job and every `e2e-*` job except `e2e-infra` and `e2e-bgp-fabric` `docker pull` from GHCR via
the `load-e2e-images` composite action instead of rebuilding.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, verify-invalid-cr-fixtures, chainsaw-lint]`

**Condition:** Runs on a `pull_request`, `schedule` or `workflow_dispatch` event,
and only when `build-e2e-images == 'true'` and no gate job failed. On the nightly
chaos run the resolver sets the flag for the five `e2e-chaos` entries, and the job
builds their coverage-instrumented `:cover` operator images. The resolver sets that flag when any job downstream of this one is
scheduled, so the four-way OR the job used to carry lives in one place. Uses `always()` so the job runs when upstream Go jobs are
skipped (e.g. pure E2E test-definition PRs where `go=false`). Skipped on PRs from
forks, like every other self-hosted job: each states
`github.event.pull_request.head.repo.fork != true` in its own `if:`, which
`tests/unit/ci/self_hosted_fork_guard.bats` enforces. The workflow's `GITHUB_TOKEN`
is also read-only on `packages:` for forked `pull_request` events, so a GHCR push
would fail.

**Permissions:** `contents: read`, `packages: write` (required for GHCR push).

**Outputs:** `image-map`, the JSON object every consumer resolves its images through.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) with full history, which the resolver's revision check reads, and with `persist-credentials: false`, so no token lies in `/github/runner_temp` for the build users of step 5 to read |
| 2 | `docker/setup-buildx-action@v4` | Provides `docker buildx imagetools inspect`, which the resolver of step 4 reads digests and revision annotations with; the job runs no BuildKit build |
| 3 | `registry-login` composite action | Authenticates to GHCR with `GITHUB_TOKEN` |
| 4 | Resolve images | Runs `hack/ci-resolve-e2e-images.sh` with `changed-operators`, `changed-services`, `changed-tempest`, `changed-proxy`, `changed-ovn` and `changed-libvirt`, and with `BUILD_COVER_IMAGES` true when `e2e-operator`, `e2e-chaos` or `tempest` will run; writes the `BUILD_*` variables, `OVN_VERSION` and the `image-map` output |
| 5 | Build Nix images | Only when `BUILD_NIX_IMAGES` is true. Runs `hack/ci-nix-build-e2e-images.sh` in the `nixos/nix` container (`docker://nixos/nix`, pinned by tag and digest): builds the flake attribute `<svc>-<rel_>-image` for each `<service> <release>` line of `BUILD_SERVICE_IMAGES` (`<image>-<rel_>-image` for a line with a third field, such as `nova 2026.1 nova-compute`), `tempest-<rel_>-image` for each release of `BUILD_TEMPEST_RELEASES`, `ovn-image` when `BUILD_OVN` is true, `libvirt-image` when `BUILD_LIBVIRT` is true, `keystone-federation-proxy-image` when `BUILD_PROXY` is true, `<op>-operator-image` for each name in `BUILD_OPERATORS` and `<op>-operator-cover-image` for each name in `BUILD_COVER_OPERATORS` in one `nix build`, as build users of its own, and writes each image stream to `.nix-e2e/<name>-<release>.tar` (`ovn-<OVN_VERSION>.tar` for ovn, `libvirt-latest.tar` for libvirt, `keystone-federation-proxy-latest.tar` for the federation proxy, `<op>-operator-latest.tar` for an operator, `<op>-operator-cover.tar` for its coverage-instrumented variant) |
| 6 | Load Nix images | Only when `BUILD_NIX_IMAGES` is true. `docker load` of each tar listed in `.nix-e2e/images.txt`, tagged `<IMAGE_PREFIX>/<name>:<release>` (`<IMAGE_PREFIX>/<op>-operator:latest` for an operator, `<IMAGE_PREFIX>/<op>-operator:cover` for a cover image), then the tar is removed |
| 7 | Tag federation proxy image | Only when `BUILD_PROXY` is true. Tags `<IMAGE_PREFIX>/keystone-federation-proxy:latest`, which step 6 loaded, as `<IMAGE_PREFIX>/keystone-federation-proxy:dev`, the tag the keystone federation suites and step 10 address |
| 8 | Tag operator images | Tags `<IMAGE_PREFIX>/<op>-operator:latest`, which step 6 loaded, as `<IMAGE_PREFIX>/<op>-operator:dev` for each name in `BUILD_OPERATORS`, the tag the suites and step 10 address |
| 9 | Verify operator images | Runs `tests/container-images/verify_operator_image.sh` on `<IMAGE_PREFIX>/<op>-operator:dev` for each name in `BUILD_OPERATORS`: the layout of `nix/lib/static-image.nix`, `/usr/bin/manager` as `65532:65532`, and the four static labels alone. Each `<IMAGE_PREFIX>/<op>-operator:cover` of `BUILD_COVER_OPERATORS` runs with the third argument `cover`, which expects the description `CobaltCore OpenStack <op> operator, coverage-instrumented` |
| 10 | Push E2E images to GHCR | For each image built above, `docker tag` to `<repo>:e2e-${run_id}-<orig_tag>` and `docker push`: the operator images under `<op>-operator:dev`, the cover images under `<op>-operator:cover` (`e2e-${run_id}-cover`), `<IMAGE_PREFIX>/ovn:<OVN_VERSION>` only when `BUILD_OVN` is true, `<IMAGE_PREFIX>/libvirt:latest` only when `BUILD_LIBVIRT` is true |

`hack/ci-resolve-e2e-images.sh` derives the image set from the tree: an operator image
per `operators/<op>/` with a `go.mod`, a service image per (operator, release) pair in
`releases/*/source-refs.yaml`, a derived image per release of the service it is built
from (`nova-compute` from `nova`, built whenever that `nova` image is), a Tempest image
per `releases/<release>/`, the federation proxy, the OVN daemon image under the
version `hack/ci-resolve-ovn-version.sh` reads from `images/ovn/source.json`, and the
libvirt image as `libvirt:latest`. An image whose sources this pull request changed is
built here and mapped to its run-scoped tag. Every other image is mapped to the index
digest behind its published tag (`<op>-operator:latest`, `<svc>:<release>`,
`tempest:<release>`, `keystone-federation-proxy:latest`, `ovn:<version>`,
`libvirt:latest`), which the run pulls instead of rebuilding.
A source that has never been published, the state of a new operator before its first
merge, is built instead of failing the run.

The coverage-instrumented operator images are keyed `<IMAGE_PREFIX>/<op>-operator:cover`.
When `e2e-operator`, `e2e-chaos` or `tempest` will run, step 4 passes
`BUILD_COVER_IMAGES=true`, and the resolver adds that key for all ten operators,
whether or not the pull request changed one, so a pull request that only adds a
suite is measured too. `main` never publishes a cover image, so each is built,
mapped to `<op>-operator:e2e-${run_id}-cover` and listed in
`BUILD_COVER_OPERATORS`, which also switches the Nix step on. `cleanup-e2e-tags`
prunes the tags with the rest of the run's. Any other value of
`BUILD_COVER_IMAGES` adds no key. The three jobs fill their operator `:dev`
refs from these images ([Operator coverage](#operator-coverage)).

An operator image is reused only when every commit in the checkout that touches the
operator's sources is in the history of the commit its index annotation
`org.opencontainers.image.revision`, written by `merge-operator-images`, names. Those
sources are the paths of the
operator's own change filter plus `go_common`, the two filters
`hack/ci-resolve-changes.sh` marks an operator changed by. When one `build-and-push`
leg fails on `main`, `merge-operator-images` publishes nothing, and every
`<op>-operator:latest` keeps its previous revision. The resolver builds such an image
instead. It does the same for an image without a revision annotation and for a revision
the checkout does not have, and a notice in the job log names the reason.

The OVN daemon image carries no OpenStack release and no `go.mod`; its key comes
from the pin. The resolver builds it when `changed-ovn` is set or main has not
published the pinned version yet: it writes `BUILD_OVN=true`, and step 5 builds
`ovn-image` beside the other Nix images. A pin the resolver cannot read fails the step
before the map is written. The libvirt image follows the same rule through
`changed-libvirt` and `BUILD_LIBVIRT`: built when its inputs changed or `latest` is not
published yet, otherwise pulled by the digest `latest` names.

The service, nova-compute, Tempest, ovn and libvirt images are flake attributes that
share their Nix store layers. The `nixos/nix` container runs as root
in the runner's workspace and builds without the Nix sandbox, which an unprivileged
container cannot create, so its builders run as build users of their own that can
neither open the runner's Docker socket nor write the workspace, and the job's checkout
persists no token for them to read. Its script gives
`.nix-e2e/` back to the owner of the workspace on exit, so the runner can delete it
([e2e builds](./nix-image-build.md#e2e-builds)). A reused image is never tagged in the
registry: the consumers pull it by digest, which is what keeps the run-scoped tag off
the published version that `cleanup-e2e-tags` would then refuse to prune.
`tests/unit/hack/ci_resolve_e2e_images.bats` pins the decisions against a stubbed
registry.

GH-310 replaced the previous `docker save | zstd | upload-artifact` transport with
GHCR push/pull because the 355 MB single-blob artifact intermittently timed out at
the 5-minute `actions/download-artifact` window. Layer-level pull retries plus the
GHCR CDN dramatically reduce the failure rate.

Timeout: 120 minutes. The job needs 45 without the ovn and libvirt images. A run that
builds the ovn image without a cached build of the pin compiles Open vSwitch and OVN
from source, and one that builds the libvirt image compiles libvirt and QEMU, which is
what the `build-ovn` and `build-libvirt` jobs of `build-images.yaml` budget 60 minutes
for; one `nix build` builds both side by side. The ten cover images build in the same
`nix build` and take about 6 minutes of the slack. Every E2E job gates on `build-e2e-images` succeeding, so a job killed at its
timeout costs the pull request its whole E2E coverage.

### e2e-operator

End-to-end operator test using kind cluster and Chainsaw.
Pulls pre-built images from GHCR via the `load-e2e-images`
composite action, deploys the infrastructure stack and operator via Helm, and runs
Chainsaw E2E test suites.

**Dependencies:** `needs: [changes, build-e2e-images]`
**Condition:** Runs on `pull_request` from this repository (not a fork) only when `has-e2e-operators == 'true'` and `build-e2e-images` succeeded.
**Permissions:** `contents: read`, `packages: read` (required for GHCR pull).

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `create-kind-cluster` composite action | Clears any cluster a cancelled job left on the runner, then creates the kind cluster (`cobaltcore`) at the kind of `hack/install-test-deps.sh` from `hack/kind-config-audit.yaml`, whose API server writes the audit log step 12 reads |
| 4 | `load-e2e-images` composite action | Pulls run-scoped GHCR tags and re-tags to canonical local refs; `operator-variant: cover` fills every `<op>-operator:dev` ref from the coverage-instrumented `<op>-operator:cover` image ([Operator coverage](#operator-coverage)) |
| 5 | `kind load docker-image` | Loads the operator image, one service image per release under `releases/` (2026.1 and 2026.2 today) and the 2026.1-upgraded image into kind, plus `ovn:<pin>` on the `ovn` and `neutron` legs; the `nova` leg also loads the five sibling operator images, the sibling service images for every release (`keystone`, `placement`, `glance` and `neutron` at 2026.1 and 2026.2) and `ovn:<pin>`; the `c5c3` leg, which ships no service image, loads `keystone:2026.1` as the shell its `env-key-material` suite runs in; for `ovn` it loads `keystone:2026.1` as well, for the `python3` that the probe pods of its `network-policy-egress` suite run and the OVN image leaves out |
| 6 | `setup-e2e-infra` composite action | Installs Flux CLI, test deps, and deploys infra stack; the `ovn`, `neutron` and `nova` legs pass `WITH_OVN_KERNEL_MODULES: true`, the `cinder` and `nova` legs pass `WITH_MESSAGING: true`, and the `cinder` leg alone passes `WITH_NFS: true` |
| 7 | `hack/ci-deploy-operator.sh` (sibling operators) | `nova` leg: keystone-, placement- and glance-operator; `neutron` and `nova` legs: ovn-operator; `nova` leg: neutron-operator. Each goes into its `<op>-system` Namespace, ahead of the matrix operator |
| 8 | `hack/ci-deploy-operator.sh` | Installs CRDs and deploys operator via Helm; the job-level `E2E_COVERAGE: "true"` gives this operator and the siblings of step 7 a coverage counter volume and `GOCOVERDIR` |
| 9 | `chainsaw test` | Runs E2E tests from `tests/e2e/<operator>/` and `tests/e2e/<operator>-operator/`, among them the operator's `env-key-material` suite, which reads the operator pod's spec and process environment for key material, and, for every operator but `c5c3`, its `network-policy-egress` suite, which probes the chart's NetworkPolicy on a second release; a `nova` shard runs its half of the suite directories |
| 10 | `hack/ci-dump-diagnostics.sh` (always) | Dumps operator pods, all pods, node pressure (capacity and allocated requests, containers with restarts and their last termination reason, per-pod memory working set, kernel OOM lines from the kind node), events, operator logs |
| 11 | `hack/ci-dump-diagnostics.sh` (always, sibling operators) | The `neutron` leg dumps `ovn-system`; the `nova` leg dumps `keystone-system`, `placement-system`, `glance-system`, `ovn-system` and `neutron-system`, one call per operator under `OPERATOR_ONLY=1` so only the three sections that differ per operator are emitted again |
| 12 | `hack/ci-rbac-usage-report.sh` (always, `continue-on-error`) | Diffs the requests of the operator's ServiceAccount in the kube-apiserver audit log against the ClusterRole its markers render and prints the [RBAC usage report](../testing/rbac-usage-audit.md); never fails the job |
| 13 | Upload RBAC usage report (always) | Uploads `_output/rbac-usage/` as the `rbac-usage-<operator>` artifact, `rbac-usage-nova-<shard>` on a `nova` shard (14-day retention) |
| 14 | Upload JUnit report | Uploads test results as the `e2e-<operator>-junit-report` artifact, `e2e-nova-<shard>-junit-report` on a `nova` shard (14-day retention) |
| 15 | Collect operator coverage (always, `continue-on-error`) | `hack/ci-collect-e2e-coverage.sh e2e`: final flush, one profile per operator, the totals in the job summary |
| 16 | Upload operator coverage | Only when step 15 found a profile. Uploads the profiles to Codecov under `e2e-<op>` and `e2e-common` |
| 17 | `hack/ci-delete-kind-cluster.sh` (always) | Deletes the kind cluster; a cluster that survives is a warning, never a job failure |

**Matrix strategy:**

The `e2e-operator` job of `ci.yaml` passes the legs as the `matrix` input
(`matrix: ${{ needs.changes.outputs.e2e-operator-legs }}`), which
`ci-e2e-operator.yaml` reads:

```yaml
strategy:
  fail-fast: false
  matrix: ${{ fromJson(inputs.matrix) }}
```

The operator matrix is dynamically constructed by the `changes` job, including only operators
whose code (or shared code) changed. Its `Shard the e2e-operator matrix` step
turns the `e2e-operators` output into `e2e-operator-legs`: one leg per
operator, except `nova`, which becomes two legs with `shard: "1"` and
`shard: "2"`. The publish jobs keep reading `e2e-operators`, so they still see
`nova` once. The `imagePullPolicy: Never` Helm value ensures the
kind-loaded image is used instead of attempting a registry pull. The service
images the operator renders are loaded into kind under their published tag, so
`hack/ci-deploy-operator.sh` also sets the operator's default image pull
policy to `IfNotPresent` (`DEFAULT_IMAGE_PULL_POLICY`); without it a tag would
resolve to `Always` and kubelet would pull the published image over the pull
request's build. Timeout: 68 minutes, 150 for each `nova` shard.

**The two OVN legs.** `ovn` ships no per-release service image. Its Pods all
run `ghcr.io/c5c3/ovn:<pin>`, where `<pin>` is what
`hack/ci-resolve-ovn-version.sh` reads out of `images/ovn/source.json`. The
`Resolve E2E images` step appends that ref and `Load images into kind` loads it.

The `neutron` leg loads the same image plus `ovn-operator:dev`, and deploys the
ovn-operator into `ovn-system` ahead of the neutron-operator. A Neutron stays
out of `Ready` until an OVNCentral publishes its Northbound and Southbound
addresses, and a NeutronMetadataAgent resolves an OVNChassis. That second
operator gets a diagnostics dump of its own with `OPERATOR: ovn`, since the
first dump derives its Namespace from the matrix operator and never looks at
`ovn-system`.

Both legs set `WITH_OVN_KERNEL_MODULES: true` on the `setup-e2e-infra` step,
which loads `openvswitch` and `geneve` on the kind node for the chassis
DaemonSets. See
[Kernel-module-dependent suites](#kernel-module-dependent-suites).

**The cinder leg.** Its `setup-e2e-infra` step carries `WITH_NFS: true` and
`WITH_MESSAGING: true`, neither of which `hack/deploy-infra.sh` installs by
default: the suites mount their volumes as inline CSI volumes from the kind NFS
export, and each one takes its own vhost on the `shared-rabbitmq` broker. The
chainsaw step runs with `--parallel 2`, as the `neutron` and `nova` legs do. A
cinder suite brings up three or four Deployments, a db-sync Job and a probe
pod, and four of those at once do not fit on the kind node of the self-hosted
runner; the other legs keep the shared config's `parallel: 4`. Chart-level
suites live in `tests/e2e/cinder-operator/`, which the `-operator` directory
probe appends to `tests/e2e/cinder/`. The leg runs on a `self-hosted` runner,
like every leg, and one diagnostics dump covers it, because it deploys a single
operator. See [Cinder E2E Test Suites](../testing/cinder-e2e-tests.md).

**The nova leg.** It deploys five sibling operators through
`hack/ci-deploy-operator.sh` before the nova-operator: keystone, placement,
glance, ovn and neutron, each into its own `<op>-system` Namespace.
`spec.keystoneEndpoint` and `spec.serviceUser` are required on the Nova CRD,
and a booted server needs a Placement allocation, a Glance image and a Neutron
port. The Neutron waits on a live OVNCentral, so the ovn-operator comes with
it, and the `compute-node-pool` suite runs a single-node OVNChassis beside it
for its NovaCompute. A sibling deploy that fails stops the job at `helm
install --wait --timeout 120s`, the chainsaw step is skipped, and the dumps
still run. The `setup-e2e-infra` step passes `WITH_MESSAGING: true`: every Nova
process dials the bus, and the scheduler and the conductor report ready off
their broker connection. It passes `WITH_OVN_KERNEL_MODULES: true` for that
chassis. `WITH_NFS` stays off, since `spec.endpoints.cinder` is opt-in on the
Nova CRD.

On top of `nova-operator:dev`, `nova:2026.1` and `nova:2026.2`,
the leg also resolves the five sibling operator images; `keystone`,
`placement`, `glance` and `neutron` at every release each one ships (2026.1
and 2026.2 today, per `hack/ci-service-image-releases.sh`);
`nova-compute` at every nova release, which the NovaCompute pool runs;
`ovn:<pin>`; and `tempest:2026.1`, whose `openstack` client is what the
catalog, seed and verify Jobs of the functional suites run, on every
per-release suite, so it is loaded once. It loads the whole list in one
`kind load docker-image` call, so the base layers the service images share go
onto the node once. Every release is there so a 2026.1 or 2026.2 Nova suite
can pair with siblings of its own release. The suites the leg carries are the
eighteen under `tests/e2e/nova/` and the chart-level `metrics` and
`env-key-material` suites under `tests/e2e/nova-operator/`, described in
[Nova E2E Test Suites](../testing/nova-e2e-tests.md).
Chainsaw runs with `--parallel 2`, because a full-stack Nova suite carries a
Keystone, an OVNCentral, a Neutron, a Placement, a Glance and the five Nova
workloads. The wall is
`timeout-minutes: ${{ matrix.operator == 'nova' && 150 || 68 }}`, so only this
leg pays for its image loads, its sibling deploys and the suites stacked on
it.

The leg runs as two shards, `e2e-operator (nova, 1)` and
`e2e-operator (nova, 2)`, each on its own runner and kind cluster with the
full bring-up above. As a single leg it took 125 to 137 minutes, until
`compute-node-pool`, 27 minutes that no other suite runs beside, pushed it past
its 150-minute wall on 2026-09-24. The `Run E2E tests` step names the
suites of shard 2 (`compute-node-pool`, `invalid-novacompute-cr`,
`basic-deployment-2026-2`, `release-upgrade`, `healthcheck`,
`deletion-cleanup`, `pod-security-restricted` and `namespace-scoped-rbac`) and gives shard 1 every other suite directory of
`tests/e2e/nova/` and
`tests/e2e/nova-operator/`, so a new suite runs in shard 1 until it is moved.
Each shard takes three of the six suites that run 24 to 30 minutes, which puts
both at about 80 to 95 minutes.
`tests/unit/ci/nova_e2e_matrix.bats` fails when a suite runs in neither
shard or in both.

A third step, `Dump diagnostic info (nova siblings)`,
calls `hack/ci-dump-diagnostics.sh` once per sibling under `always()`, each
with `OPERATOR_ONLY=1`: the dump above it already emitted the infrastructure
block and the `openstack` Namespace's Job and pod logs, which do not change
with `OPERATOR`.

Nova stays out of the two-cluster placed-services suite
(`tests/e2e-multicluster/placed-services/`), decided on 2026-09-17. That suite
proves where the children land. It also runs an `OVNChassis` and a
`NeutronMetadataAgent` on the management cluster against the node ports of the
`OVNCentral` placed on the target, which is why the `e2e-multicluster` job sets
`WITH_OVN_KERNEL_MODULES` and loads the OVN and Neutron images into the
management cluster. Every target-cluster-access grant a Nova would touch
(Deployments, Jobs, CronJobs, HTTPRoutes, NetworkPolicies,
HorizontalPodAutoscalers) the placed Keystone, Barbican, OVNCentral and Neutron
cover already. The placed Neutron runs against a broker address that resolves
nowhere (`rabbitmq.openstack.invalid`), which a Nova cannot do: membership
would mean a real broker on the target cluster, a seventh operator on the
management cluster and an eighth image inside a 90-minute job. The operator's
envtest keeps Nova's remote teardown covered. Compute clusters attach since
#1013 ([Connect a Compute Cluster](../../guides/nova/connect-a-compute-cluster.md));
no suite runs Nova against a real second cluster yet
([What this repository tests](../../guides/nova/connect-a-compute-cluster.md#what-this-repository-tests)).
#1019 does not reopen it.

### e2e-operator-upgrade

Operator helm-upgrade-in-place E2E, one matrix job per operator. Each job installs
the chart and image that `tests/e2e-operator-upgrade/<op>-helm-upgrade/baseline.yaml`
pins as the baseline, brings the suite's CR to Ready, then `helm upgrade`s the release
to the in-repo chart, CRDs and `:dev` image. The suite asserts that the deployed CR
keeps its workloads, its `status.installedRelease` and its Ready condition. The
keystone suite also applies the in-repo CRDs before the upgrade and checks its
Keystone while the released operator still runs it (the
[CRD window](../testing/operator-upgrade-e2e-tests.md#the-crd-window)). The keystone
job then runs a second pass: it installs the baseline again and runs
`keystone-helm-upgrade-pod-kill`, which kills every operator pod in the middle of the
upgrade. See [Operator Upgrade E2E Tests](../testing/operator-upgrade-e2e-tests.md)
for the suites.

**Dependencies:** `needs: [changes, build-e2e-images]`
**Condition:** Runs on `pull_request` from this repository (not a fork) when
`e2e-operator-upgrade == 'true'`, `build-e2e-images` succeeded, and no dependency failed or was cancelled. The
resolver sets that flag when `e2e-operator-upgrade-operators` names an operator.
**Permissions:** `contents: read`, `packages: read` (required for GHCR pull).

The job has no steps of its own. It calls the reusable workflow
`.github/workflows/e2e-operator-upgrade.yaml` with `operators` set to
`e2e-operator-upgrade-operators` and `image-map` set to the output of
`build-e2e-images`. Its checks therefore read
`e2e-operator-upgrade / e2e-operator-upgrade (<op>)`. A pull request runs the job of
every operator whose Go code is affected (`go_common` included, as for
`e2e-operator`) or whose suite changed, and all ten when an input the suites share
changed; see [Change classes and labels](#change-classes-and-labels).

The reusable workflow takes three inputs: `operators` (the `{"operator":[...]}`
matrix), `image-map`, and `ref`, the commit to check out (empty for the caller's).
A called workflow does not inherit the caller's `env`, so it sets `REGISTRY`,
`IMAGE_PREFIX`, `KIND_CLUSTER`, `HELM_VERSION` and the
`BARBICAN_SECRET_STORE_GRANTS` of `e2e-operator` itself; its kind cluster takes the
kind of `hack/install-test-deps.sh`, as every other. Its one job, `upgrade`,
runs on `self-hosted` with `fail-fast: false` and a 68-minute timeout:

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out `ref` |
| 2 | `azure/setup-helm@v5` | Installs Helm CLI `HELM_VERSION` for the registry login and the chart pull |
| 3 | `create-kind-cluster` composite action | Creates the kind cluster |
| 4 | `Resolve the upgrade leg` | Runs `hack/ci-operator-upgrade-leg.sh`, which writes the operator's image refs, its infrastructure opt-ins, its sibling operators, whether it needs the c5c3-operator's watched CRDs, and the `with-chaos-mesh` and `pod-kill-suite` outputs of the second pass (keystone only) |
| 5 | `load-e2e-images` composite action | Pulls the refs of step 4 through `image-map` |
| 6 | `Load images into kind` | One `kind load docker-image` call for every ref |
| 7 | `Log in to GHCR for Helm` | `helm registry login` with the job's token |
| 8 | `Fetch released operator baseline` | Runs `hack/ci-fetch-released-operator.sh`, which pulls the pinned chart and image and writes `chart_dir` and `image_tag` |
| 9 | `setup-e2e-infra` composite action | Deploys the infrastructure with the `WITH_CHAOS_MESH`, `WITH_NFS`, `WITH_MESSAGING` and `WITH_OVN_KERNEL_MODULES` of step 4 |
| 10 | `Install CRDs watched by the c5c3-operator` | c5c3 only: the keystone, horizon, glance and placement CRDs and `hack/ci-deploy-korc.sh` |
| 11 | `Deploy sibling operators` | neutron only: the ovn-operator at `:dev` through `hack/ci-deploy-operator.sh` |
| 12 | `Deploy released operator (baseline)` | `hack/ci-deploy-operator.sh` with `CHART_DIR` and `IMAGE_TAG` from step 8, into `<op>-system` |
| 13 | `Run operator upgrade E2E` | `chainsaw test` of `tests/e2e-operator-upgrade/<op>-helm-upgrade/` |
| 14 | `Reinstall released operator (pod-kill baseline)` | When `pod-kill-suite` is `true`: `helm uninstall --wait` of the release, then `hack/ci-deploy-operator.sh` with the env of step 12, which also applies the released CRDs again |
| 15 | `Run operator upgrade pod-kill E2E` | When `pod-kill-suite` is `true`: `chainsaw test` of `tests/e2e-operator-upgrade/<op>-helm-upgrade-pod-kill/` with `--report-name chainsaw-operator-upgrade-pod-kill-report` |
| 16 | `Dump diagnostic info` | `hack/ci-dump-diagnostics.sh` for the operator, then `OPERATOR_ONLY=1` for each sibling (always) |
| 17 | `actions/upload-artifact@v7` | Uploads `e2e-operator-upgrade-<op>-junit-report` (always) |
| 18 | `Delete kind cluster` | `hack/ci-delete-kind-cluster.sh` (always) |

Each suite's step 3 except keystone's upgrades the release through
`hack/ci-deploy-operator.sh` with `HELM_UPGRADE=true`, so the upgrade passes the
values the baseline install passed. The keystone suite runs its own `helm upgrade`
with its own `--set` list.
Steps 14 and 15 run after a first suite that passed. Their report name keeps the
JUnit file of step 13.
Blocking (no `continue-on-error`). The keystone job took 10 to 12 minutes in the pull
request runs of 2026-10-20 and 2026-10-21, before the second pass added the Chaos
Mesh install, the reinstall and about 12 minutes of suite.

The same workflow runs after every publish on `main`.
`.github/workflows/operator-upgrade.yaml`, named `Operator Upgrade`, triggers on
`workflow_run` when the `CI` or the `Build Images` workflow completes on `main`. Its
`resolve` job runs only when the triggering run was a `push`, succeeded, and came
from this repository, since `workflow_run` also fires for pull-request runs, and a
fork's branch may be named `main`. It checks out the commit that run built and runs
`hack/ci-operator-upgrade-main-matrix.sh`, which asks the registry for each
operator's `sha-<commit>` tag. The operators that have one form the matrix, except
those whose `baseline.yaml` pin equals the commit's `Chart.yaml` version: the same
publish tagged the commit's image and pushed its chart under that version, so the
baseline is the commit itself, and the script leaves the operator out with a
`::notice::` until a `Chart.yaml` bump freezes the pin. The image map sends every
published operator's `:dev` ref to the published digest and every other operator's
to `:latest`. Each further image their suites load maps to itself once the registry
confirms it exists. A ref that is not published yet, typically an `ovn:<version>`
that a push bumped before Build Images pushed it, drops the suites that need it
with a warning; the run that the Build Images completion triggers covers them. A
registry that keeps failing fails `resolve`. The `upgrade` job states the three
conditions of `resolve` in its own `if:`, since the suite runs on the self-hosted
runners, and calls the reusable workflow with that matrix, that map and `ref` set
to the commit. A run that passes
the `resolve` guards joins the concurrency group `operator-upgrade-main`, which
cancels the run in flight, so at most one runs. Every other run gets a group of its
own, because the group is chosen before any job's `if`. Main's CI runs never wait for it, because they share a concurrency group that
never cancels (see [Concurrency](#concurrency)).

### e2e-chaos

Runs Chainsaw fault and recovery tests with Chaos Mesh on kind. Pull requests
select it through changes under `tests/e2e-chaos/`, `ci:chaos` (also
`run-chaos`) or `ci:full`. Scheduled and dispatched runs exercise every leg
and disable Chainsaw's fail-fast setting so they report every suite. Every leg
gates Tempest.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images, e2e-operator]`
**Condition:** Runs on a `pull_request`, `schedule` or `workflow_dispatch` event,
and only when the pull request does not come from a fork
(`github.event.pull_request.head.repo.fork != true`, which a night reads as true),
`e2e-chaos == 'true'`, `build-e2e-images` succeeded, and no dependency failed or
was cancelled.
**Permissions:** `contents: read`, `packages: read`.

The matrix in `ci-e2e-chaos.yaml` assigns each suite directory to a leg. The legs can run
in parallel on self-hosted runners. Suites within a leg share infrastructure
and run serially. The `multinode` leg keeps singleton services on the
control-plane node so it can fault the workers, then restores them before
diagnostics and coverage collection.

Both chaos jobs, `e2e-chaos` and [e2e-chaos-random](#e2e-chaos-random), set
`WITH_REGISTRY_CACHE: "true"` in their job `env`. The
[create-kind-cluster](#composite-action-create-kind-cluster) action then
creates the cluster with the containerd registry-mirror patch, and
`make deploy-infra` starts the five pull-through proxies of
`hack/deploy-infra.sh` on the runner, or reuses the ones an earlier job left
running. The proxies and their volumes stay on the self-hosted runner, so its
next chaos job reads the image layers earlier jobs pulled from them; tags still
resolve against the origin registry. The proxies run with storage deletion on,
so registry 2.8.3 deletes a cached blob 7 days after it fetched it, which
bounds each volume. The other jobs leave the flag unset and pull from the origin
registries.

Each leg's timeout allows for cluster setup, serial suites and a stalled
suite's catch and cleanup. If the job times out first, Chainsaw can lose the
chance to write JUnit. The [nightly report](#report-nightly-chaos) tracks
measured runner time independently of these limits.

Look for `e2e-chaos-junit-report-<suite>` in the artifacts and the per-operator
diagnostics in the job log. See [Operator coverage](#operator-coverage) and
the [Chaos E2E test guide](../testing/chaos-e2e-tests.md) for running and
debugging the suites.

![Two panels. The first shows the chaos test bed and the six steps of a suite. Chainsaw on the runner applies the service resources and asserts the baseline, applies the chaos resource, a PodChaos or a NetworkChaos, waits until the fault is injected, asserts the behaviour under the fault, deletes the chaos resource and asserts recovery. In the cluster, the chaos-controller-manager in the namespace chaos-mesh reconciles the chaos resource and calls the chaos-daemon on the node of a victim. The daemon kills the pod or a container, or sets rules in the network namespace of the pod. The victims are pods in the namespace openstack or in another namespace: shared-services, or the namespace of an operator. The second panel shows why a partition rule sits on the server pods. A client pod dials the ClusterIP of a Service, and kube-proxy rewrites the destination to the address of a server pod only in the root network namespace of the node. A rule in the client pods that matches the addresses of the server pods never sees one, so the partition does nothing. A rule in the server pods matches the source address of the client pod, which the packet still carries, and drops it.](../../diagrams/test-chaos-bed.svg)

### Kernel-module-dependent suites

A suite whose workload needs host kernel modules enters CI non-blocking: it
runs on the `self-hosted` runners with `continue-on-error: true`. A separate,
later change flips it to blocking, once its pass history on `main` justifies
the flip. The `e2e-chaos` entries are the exception since #1388: their
NetworkChaos and OVN suites gate from their first run (see
[e2e-chaos](#e2e-chaos)).

**Blocking baseline.** The suite that earns the flip first is the single-node
one on `hack/kind-config.yaml`: the DaemonSet renders, its pods start, and the
chassis registers itself in the OVN southbound database. Neither assertion
needs a second schedulable node.

**Multi-node legs.** A suite that does need one uses
`hack/kind-config-multinode.yaml` (one control-plane node plus two workers) in
a job or a matrix entry of its own, never on a runner that also holds a
`hack/kind-config.yaml` cluster. Both configs bind the same host ports, so the second cluster fails to
create. The `e2e-multicluster` job sidesteps the same collision by creating its
management cluster with no kind config.

The job passes cluster configuration through the `config:` input of the
`create-kind-cluster` step. `setup-e2e-infra` sets `SKIP_KIND_CREATE: "true"`,
so `hack/deploy-infra.sh` sees an existing cluster and warns that `KIND_CONFIG`
is ignored.

The modules come from `WITH_OVN_KERNEL_MODULES=true` in the `setup-e2e-infra`
step's `env`, which threads through to `hack/deploy-infra.sh` and runs
`modprobe` for `openvswitch` and `geneve` before the cluster is created. The
load is best-effort, through the helper that also loads the chaos suite's
`ip_set` and `sch_netem` modules. On a host without root or passwordless sudo
it logs a warning and continues, and the suite then fails on its own
assertions.

**Where each OVN suite sits (author's decision, 2026-08-27).** The single-node
chassis baseline (`tests/e2e/ovn/chassis-single-node`) and the Neutron
metadata-agent suite (`tests/e2e/neutron/metadata-agent`) run blocking, inside
the `e2e-operator` legs for `ovn` and `neutron`. Both assert what one node can
answer. The `nova` leg loads the modules too: its `compute-node-pool` suite runs
a single-node chassis for the gate its `NovaCompute` pod waits on. The `e2e-ovn-overlay` job takes the non-blocking entry described above.

**The BGP fabric suite.** `e2e-bgp-fabric` needs the `vrf` module: the suite
creates the VRF devices `fabric` and `ovnvrf42` on the kind node, and frr-k8s
runs its BGP sessions in the first. No `setup-e2e-infra` flag loads the module.
The kernel loads it when the suite's privileged Pod creates the first VRF
device, and on a kernel without it the Pod prints
`ERROR: cannot create a VRF device; the node kernel has no vrf module` and the
suite fails in its second step. The job takes the non-blocking entry described
above.

**The OVN fabric suites.** `fabric-advertised-route` and
`neutron-bgp-floating-ip` in `e2e-ovn-overlay` need the `vrf` module beside
`openvswitch` and `geneve`. Their `OVNChassis` creates the
VRF `fabric` through the `fabric-node` container, and `ovn-controller` creates
`ovnvrf42` and `ovnvrf10`. No `setup-e2e-infra` flag loads the module either: the
kernel loads it at the first `ip link add ... type vrf`, and on a kernel without
it `fabric-node` exits with
`ERROR: cannot create the VRF device fabric on <node>; the node kernel has no vrf module`
and the chassis never turns Ready. The job is non-blocking already.

### e2e-chaos-random

The random chaos run of #1395: faults drawn from
`tests/chaos-random/catalogue.yaml` and applied as one Chaos Mesh `Workflow`
against a full ControlPlane on kind while the dizzy soak churns, then judged by
`hack/chaos-random.sh`. The [Random runs](../testing/chaos-e2e-tests.md#random-runs)
section of the chaos page describes the draw, the Workflow and the verdict.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs on a `pull_request`, `schedule` or `workflow_dispatch` event,
and only when the pull request does not come from a fork
(`github.event.pull_request.head.repo.fork != true`, which a night reads as true),
`e2e-chaos-random == 'true'`, `build-e2e-images` succeeded, and no
dependency failed or was cancelled. The resolver sets the flag from the
`tests_chaos_random` class on a pull request, under `ci:full` and on every
night; `ci:chaos` and `run-chaos` leave it off. It gates like every `e2e-chaos` entry.
**Permissions:** `contents: read`, `packages: read`.

The job runs on `self-hosted` with `timeout-minutes: 120`, the wall the author
of #1395 set in place of the 90 minutes of D6 of #1386: the plane takes about
50 minutes to come up, as in `e2e-controlplane`, and the run takes the
2-minute warm-up, the 30-minute window, the 10-minute tail and its checks.
`OPERATOR_REPLICAS: "1"` deploys one replica per operator, and
`WITH_REGISTRY_CACHE: "true"` runs the job through the registry caches, as in
[e2e-chaos](#e2e-chaos).

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | Create kind cluster | `hack/kind-config.yaml`, with the containerd registry-mirror patch |
| 3 | Resolve OVN version | `hack/ci-resolve-ovn-version.sh` |
| 4 | Load E2E images, Load images into kind | The ten `:dev` operator images, the eight 2026.1 service images, `ovn:<OVN_VERSION>` and `tempest:2026.1` |
| 5 | Setup E2E infrastructure | `WITH_CONTROLPLANE=true`, `CONTROLPLANE_OPERATORS=external`, `WITH_CONTROLPLANE_CR=false`, `WITH_NFS=true`, `WITH_MESSAGING=true`, `WITH_OVN_KERNEL_MODULES=true`, `WITH_CHAOS_MESH=true`, `WITH_DIZZY=true` and `WITH_METRICS_SERVER=true`, whose resource metrics `memory-growth` judges |
| 6 | Deploy K-ORC | `hack/ci-deploy-korc.sh` |
| 7 | Deploy the ten operators | `hack/ci-deploy-operator.sh` for keystone, horizon, glance, placement, barbican, ovn, neutron, cinder, nova and c5c3, each into `<op>-system`, in the order of `e2e-controlplane` |
| 8 | Bring up the random chaos plane | `hack/chaos-random.sh up` with `CHAOS_RANDOM_ENV=ci`, within `timeout-minutes: 40` |
| 9 | Run random chaos | `hack/chaos-random.sh run` with `CHAOS_RANDOM_ENV=ci` and `CHAOS_RANDOM_SEED: ${{ github.run_id }}`, within `timeout-minutes: 65` |
| 10 | Dump diagnostic info | `if: always()`: `OPERATOR=c5c3`, then one `OPERATOR_ONLY=1` pass per other operator |
| 11 | Upload JUnit report, Upload the random run | `_output/reports/` as `e2e-chaos-junit-report-random`, which `report-nightly-chaos` downloads, and `_output/chaos-random/` as `e2e-chaos-random-report`, both for 14 days |
| 12 | Delete kind cluster | `hack/ci-delete-kind-cluster.sh`, `if: always()` |

The seed is the run id, so `CHAOS_RANDOM_ENV=ci CHAOS_RANDOM_SEED=<run id> make chaos-random-draw`
prints the plan of a red night without a cluster. `e2e-chaos-random-report`
holds `plan.json`, `windows.tsv`, `targets.tsv`, the soak's report under
`soak/`, the gzipped logs of the plane's pods under `logs/`,
`random-verdict.json` and `report.md`. The job's diagnostics dump keeps about
30 lines a pod, so `logs/` is where a red night's API and service errors are.

### report-nightly-chaos

Files a red nightly chaos run on tracking issues. It runs after the seven
`e2e-chaos` entries and `e2e-chaos-random` of a scheduled run and reads the run's
job listing and the JUnit reports of the entries and the random run.

**Dependencies:** `needs: [changes, build-e2e-images, e2e-chaos, e2e-chaos-random]`
**Condition:** `always() && github.event_name == 'schedule'`. It runs on a green
night too, for the step summary, and never on a dispatch, as in `flux-path.yaml`.
**Permissions:** `contents: read`, `issues: write`, `actions: read`. It is the only
job of the workflow that holds `issues: write`, and it runs on `ubuntu-latest`,
so no `self-hosted` job can write an issue.

The job runs on `ubuntu-latest` with `timeout-minutes: 10`.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/download-artifact@v8` | Downloads every `e2e-chaos-junit-report-*` artifact into `_output/nightly/<artifact>/`, under `continue-on-error: true`: an entry that hit its wall uploaded no report |
| 3 | `Report the night` | Runs `hack/ci-report-nightly-chaos.sh` with `RUN_ID`, `RUN_URL`, `REPORT_SHA`, `REPORTS_DIR: _output/nightly` and `BUDGET_MINUTES: "780"` |

The script lists the run's jobs (`gh api --paginate .../jobs?filter=latest`) and
files each finding through `hack/ci-report-red-run.sh`, which comments on the open
`github-actions[bot]` issue of that title or opens one:

| Title | Filed when |
| --- | --- |
| `Nightly chaos suite <suite> is red` | Once per failed suite of an entry that is not green, read from its JUnit report by `hack/ci-junit-failed-suites.py`. The job `e2e-chaos-random` reports as the entry `random`, and each failed check of its verdict is a suite `random-<check>`, such as `Nightly chaos suite random-quiet-tail is red` |
| `Nightly chaos leg <leg> is red` | An entry that is not green and names no failed suite: it hit its wall, a step outside the suites failed, or its report is missing or unreadable. The result is the job's conclusion |
| `Nightly chaos run is red` | No entry ran. The result is the conclusion of `changes`, else of `build-e2e-images`, and `missing` when the listing lacks the job |
| `Nightly chaos run is over its runner budget` | The completed `self-hosted` jobs of the run took more than `BUDGET_MINUTES` together, with a table of each job's minutes |

A suite or entry issue names the entry, the suite and the job URL, and carries the
failure message inside a fence, so an `@name` in it notifies nobody. A failed
listing files nothing and fails the job. A failed filing does not stop the next
one, and the job fails naming each title it could not file. Every night writes a
table of the entries, their conclusions, minutes and failed suites, plus the
self-hosted total against the budget, to the step summary. A green night files
nothing, and a human closes an issue once its cause is fixed. Re-running the job
comments on the same open issues and opens none.

The budget is 780 minutes, counted in measured minutes. The author of #1395 set
720 for the random run in place of the 600 of D6 of #1386, and the author of #1392
set 780 for the `multinode` entry: the scheduled nights of 2026-11-01 and
2026-11-02 measured 574 and 591 minutes, and the entry adds about 130. The walls of
the seven entries sum to 845 minutes, `e2e-chaos-random` adds 120 and
`build-e2e-images` a wall of 120, so the walls allow 1085 minutes. The job name of
the `multinode` entry, `e2e-chaos (multinode, ...`, and its artifact
`e2e-chaos-junit-report-multinode` reach the report like every entry's.

### e2e-ovn-overlay

Runs the four Chainsaw suites under `tests/e2e-ovn-overlay/` on a two-worker
kind cluster with the frr-k8s overlay, in directory order. A single node answers
the questions of `default-spread` and `geneve-datapath` with nothing, and
`make e2e` deploys no frr-k8s for the two fabric suites, so they live outside
`tests/e2e/` and get a job of their own.

- `default-spread` checks the nodes the pods run on. Its first step fails
  unless the cluster has two schedulable workers and neither carries a
  `topology.kubernetes.io/zone` label. A ballast Pod then requests 40 % of the
  first worker's allocatable CPU and memory, and the suite applies an
  `OVNCentral` that names no spread. It requires the four northd replicas two
  on each worker and the three Northbound members on both, and asserts the
  default spread on both pod templates: one zone constraint and one preferred
  anti-affinity entry on `kubernetes.io/hostname` with weight 100. Without the
  ballast both workers score alike, and the resource scorers alone already
  spread the replicas. With it, the resource scorers put all four northd
  replicas on the second worker, so the suite passes only with a node spread
  the scheduler scores on nodes without a zone label.
- `fabric-advertised-route` labels the first worker for frr-k8s, starts two FRR
  Pods as its leaf pair and applies an `OVNChassis` whose `spec.fabric`
  attaches the worker. It asserts the VRF, the peer bridges and the port mapping
  on the node, both sessions with BFD, a static route of a test logical router
  in `ovnvrf42` and at both peers while two baits reach neither, both leaf
  defaults once per uplink in `Learned_Route`, the untouched main table,
  `RoutesAdvertised`, and the teardown once the block is removed (see
  [OVN Dynamic Routing](../networking/ovn-dynamic-routing.md)).
- `geneve-datapath` brings up an `OVNCentral`, an `OVNChassis` selecting both
  workers, one logical switch port per worker, and a ping between two network
  namespaces that can only reach each other across the Geneve tunnel. The
  suite asserts `numberReady: 2` on the chassis, two `status.nodes` entries
  carrying two different system-ids, a `Port_Binding` for `lsp-a` bound to a
  chassis, and two Geneve `Encap` rows on two addresses.
- `neutron-bgp-floating-ip` attaches the first worker to two FRR Pods as above
  and runs Keystone, Neutron 2026.2 with `spec.bgp` and `spec.mtu`, and the
  agent with `spec.bgp` beside them. It asserts that the agent waits for
  `spec.fabric.providerPhysicalNetwork`, the node keys the ovn-operator writes,
  an agent that stays unready without the Northbound database, the plugin's
  routers in the Northbound database, a floating IP, the router gateway and a
  provider port at both peers as `/32` with the node's ASN and answering
  pings, the node's main tables, recovery after `ovs-vswitchd` is killed, the
  two refused networks, the ten OVN BGP API tests of neutron-tempest-plugin
  through `hack/ci-run-tempest.sh`, and the detach of Neutron, the agent and
  the chassis (see
  [Attach a Deployment to the BGP Fabric](../../guides/neutron/attach-a-deployment-to-the-bgp-fabric.md)).

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs only when `e2e-ovn-overlay == 'true'`, the upstream
`build-e2e-images` job succeeded, and no dependency failed or was cancelled.

The job runs on `self-hosted` with `continue-on-error: true` under the
kernel-module rule above, a `timeout-minutes` of 90, and creates its cluster
from `config: hack/kind-config-multinode.yaml`. `default-spread` needs no
kernel module, but it needs the two workers, so it runs in this job and is
non-blocking with it. `setup-e2e-infra` receives
`WITH_OVN_KERNEL_MODULES: "true"` and `WITH_FRR_K8S: "true"`, the second for
the frr-k8s overlay the fabric suites peer through. `hack/ci-deploy-operator.sh`
installs the ovn-operator into `ovn-system`, the keystone-operator into
`keystone-system` and the neutron-operator into `neutron-system`, and the
suites run through `make e2e-ovn-overlay`, the same target a developer calls
locally. The job loads the operator images, the OVN daemon image, and the
2026.2 `keystone`, `neutron` and `tempest` images. The OVN daemon image is
loaded at the tag `hack/ci-resolve-ovn-version.sh` reads from
`images/ovn/source.json`, so the workflow spells no version of its own. The
Neutron suite needs no message bus: the operator renders no RPC workers, and
the agent reports through the Southbound database.
Diagnostics run with `OPERATOR: ovn` and then for `keystone` and `neutron` with
`OPERATOR_ONLY=1`, and `_output/reports/` is uploaded as the
`e2e-ovn-overlay-junit-report` artifact (14-day retention), which carries the
result of all four suites. `_output/tempest-neutron-bgp/` is uploaded as
`e2e-ovn-overlay-tempest-results` without `config/tempest.conf`, which carries
the cleartext Keystone admin password. The job is non-blocking, so its result
is in those reports. The config sets `failFast: true`: a failed suite skips the
ones after it in the same run, so a red `fabric-advertised-route`, on a runner
without the `vrf` module for example, leaves `geneve-datapath` and
`neutron-bgp-floating-ip` unrun. `cleanup-e2e-tags` lists the job in its
`needs`, so the run-scoped image tags survive until it finishes.

**Path filter:** `tests/e2e-ovn-overlay/**` and `deploy/overlays/kind/frr-k8s/**`
(the `tests_ovn_overlay` class), `operators/ovn/**` (`ovn`), `images/ovn/**` and `images/backup-shifter/**`
(`image_ovn`), `operators/neutron/**` (`neutron`), and `images/neutron/**`,
`nix/locks/*/neutron/**` and `patches/neutron/**` (`image_neutron`). A shared
Go change does not schedule the job, and `ci:full` forces it on.
That includes `internal/common/deployment`, which renders the default spread
`default-spread` checks: the byte-identity pin goldens of every operator fail
on any change to the rendered default, so the path needs no job of this size.

### e2e-bgp-fabric

Runs `tests/e2e-bgp-fabric/frr-k8s-fabric-peering` against the single-node
cluster of `hack/kind-config.yaml` with the frr-k8s overlay installed. The kind
node stands in for a compute node and two FRR Pods for its leaf pair. In nine
steps the suite proves the node side of the
[BGP Fabric Contract](../networking/bgp-fabric-contract.md) on frr-k8s:

- the inert posture;
- two unnumbered eBGP sessions with BFD in the VRF `fabric`;
- the node's host routes at both peers;
- the defaults in the VRF;
- the node's untouched main table;
- the raw snippet that announces kernel routes.

The [BGP Node Substrate](../networking/bgp-node-substrate.md#what-the-suite-proves)
lists the steps.

**Dependencies:** `needs: [changes]`
**Condition:** Runs only on a `pull_request` event from this repository (not a
fork) when `e2e-bgp-fabric == 'true'`.

The job runs on `self-hosted` with `timeout-minutes: 45` and
`continue-on-error: true` under the
[kernel-module rule](#kernel-module-dependent-suites): the suite needs the `vrf`
module. It loads no run-scoped image and deploys no operator, so it needs
neither `build-e2e-images` nor a place in the `needs` of `cleanup-e2e-tags`.
`setup-e2e-infra` receives `WITH_FRR_K8S: "true"`, and the suite runs through
`make e2e-bgp-fabric`, the same target a developer calls locally. The fork
guard keeps its privileged hostNetwork and hostPID Pods off the self-hosted
runner for a fork's pull request. `_output/reports/` is uploaded as the
`e2e-bgp-fabric-junit-report` artifact (14-day retention).

**Path filter:** `tests/e2e-bgp-fabric/**` and `deploy/overlays/kind/frr-k8s/**`
(the `tests_bgp_fabric` class). A change elsewhere under `deploy/` or `hack/`
does not schedule the job, and `ci:full` forces it on. A `v*` tag push sets
the flag but does not run the job, which runs on `pull_request` events only.

### e2e-nova-libvirt

Runs the two Chainsaw suites of `tests/e2e-nova-libvirt/`, which boot servers
through Nova's libvirt driver on the one node of a `hack/kind-config.yaml`
cluster. Both bring up the 2026.1 stack of `tests/e2e/nova/compute-node-pool/`
from that suite's own fixtures, start libvirtd in the DaemonSet `libvirt-e2e`
and apply a `NovaCompute` pool with `virtType: qemu`. The guests run under
QEMU's TCG emulation, which needs no `/dev/kvm` on the runner. The suite root
sets `failFast: false`, so each suite reports its own verdict.

`server-boot` boots a server from the stack's 1 MiB zero image. It asserts
that the pool is `Ready` with its node `Active` and the compute service up,
that the rendered `compute-pool.conf` names `libvirt.LibvirtDriver` and
`virt_type = qemu`, and that the server goes `ACTIVE` with exactly one running
domain of type `qemu`. The domain's disk is a qcow2 overlay on a base file
under `/var/lib/nova/instances/_base/`. Deleting the server removes the domain
and the instance directory.

`guest-dataplane` adds Cinder on the kind NFS server, the Neutron notifier and
the metadata agent to the stack, and boots two cirros guests on one tenant
network, one of them with a volume. Probes inside that guest prove the DHCP
address, the metadata service, pings to the peer, a security-group deny and
the volume. The suite then kills libvirt and nova-compute under the running
guest with a Chaos Mesh PodChaos (the lab's faults F1 and F2), reads the
volume's counter on the backend, and runs four `tempest.scenario` tests. KVM,
live migration and north-south traffic are proven by the lab run of
[Quick Start (metal-stack)](../../quick-start-metal-stack.md). See
[Nova E2E Test Suites](../testing/nova-e2e-tests.md#the-libvirt-job).

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs only when `e2e-nova-libvirt == 'true'`, the upstream
`build-e2e-images` job succeeded, and no dependency failed or was cancelled.

The job runs on `self-hosted` with `continue-on-error: true` under the
kernel-module rule above: the pool's chassis gate needs an `OVNChassis` on the
node, and that needs `openvswitch` on the runner host. It runs alone on its
runner, since `hack/kind-config.yaml` binds host ports 443 and 8428. Its wall
is 150 minutes: about 34 before the guest suite, about 4 for the cinder
images, NFS and Chaos Mesh, and about 50 for the guest suite, with headroom
for TCG. The job's comment asks for the value to be re-derived from the first
green run. The cluster comes from `config: hack/kind-config.yaml`, and
`setup-e2e-infra` receives `WITH_OVN_KERNEL_MODULES: "true"`,
`WITH_MESSAGING: "true"`, `WITH_NFS: "true"` and `WITH_CHAOS_MESH: "true"`.
`hack/ci-deploy-operator.sh` then installs the keystone, placement, glance,
ovn, neutron, cinder and nova operators in that order, each into
`<op>-system`, and the suites run through `make e2e-nova-libvirt`, the target
a developer calls locally.

The job loads 17 images: the seven operators at `:dev`, `keystone`,
`placement`, `glance`, `neutron`, `cinder`, `nova` and `nova-compute` at
`2026.1`, the OVN daemon image at the tag `hack/ci-resolve-ovn-version.sh`
reads from `images/ovn/source.json`, `tempest:2026.1`, and `libvirt:latest`,
which the suites' DaemonSet runs with `IfNotPresent`. The tempest image runs
the `openstack` client of the suites' Jobs and of the guest suite's client pod
and Tempest run, and it carries the cirros image the guest suite seeds. The
image map resolves `libvirt:latest` to this run's build when the pull request
changed an input of the libvirt image, and otherwise to the digest `latest`
names on GHCR, so a pull request that changes the image runs the suites
against its own libvirt. The same holds for the tempest image. Diagnostics run
with `OPERATOR: nova` and then once per sibling, cinder included, with
`OPERATOR_ONLY=1`. `_output/reports/` is uploaded as the
`e2e-nova-libvirt-junit-report` artifact and `_output/tempest-nova-libvirt/`
as `e2e-nova-libvirt-tempest-results`, both with 14-day retention. The Tempest
artifact leaves out the rendered `tempest.conf`, which carries the cleartext
admin password. `cleanup-e2e-tags` lists the job in its `needs`.

**Path filter:** `tests/e2e-nova-libvirt/**`,
`tests/e2e/nova/compute-node-pool/**` and `tests/e2e/cinder/broker-vhost.sh`
(the `tests_nova_libvirt` class), `operators/nova/**` (`nova`),
`images/nova/**`, `images/nova-compute/**` and `patches/nova/**`
(`image_nova`), the libvirt image's inputs (`image_libvirt`), and the Tempest
image's inputs (`image_tempest`), whose image carries the cirros guest and the
Tempest the guest suite runs. A shared Go change does not schedule the job,
and neither does a change to the cinder, neutron or ovn operator, which their
own `e2e-operator` jobs cover. `ci:full` forces it on.

### keystone-pressure

Compares the Keystone service image a pull request built with the one `main`
last published, under dizzy's closed-loop load on Keystone's token path
(`dizzy keystone pressure`). It exists for the downstream Keystone patches of
#1456: every leg puts the numbers of both builds side by side on Keystone with
MariaDB and Memcached. The issue started from a one-process profile.
[Keystone Pressure Testing](../testing/keystone-pressure-testing.md) describes
the profiles and how to read the comparison.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs only when `keystone-pressure == 'true'`, the upstream
`build-e2e-images` job succeeded, and no dependency failed or was cancelled.

The job runs one leg per release in `keystone-pressure-releases`, on
`self-hosted` with `continue-on-error: true` and a wall of 150 minutes. Each
leg first pulls `keystone:<release>` from GHCR and tags it
`keystone:<release>-main`: that is the base. `load-e2e-images` then points
`keystone:<release>` at the image of the map, which is this run's build when
the pull request changed the Keystone image and `main`'s otherwise, and pulls
`keystone-operator:dev`. `setup-e2e-infra` brings up the default stack and
`hack/ci-deploy-operator.sh` installs the keystone-operator into
`keystone-system`. `make keystone-pressure-ab`, the target a developer calls
locally, then runs `hack/keystone-pressure-ab.sh` with
`KEYSTONE_PRESSURE_DURATION=2m` and, for the four stages of `effective-fan`,
`KEYSTONE_PRESSURE_PROFILE_DURATIONS=effective-fan=12m`:

1. It tags both images for their side and loads them and the dizzy image of
   the pin in `hack/dizzy.sh` into kind.
2. It deploys `keystone-pressure-base` and `keystone-pressure-patched` in
   `openstack`, each with a database of its own on `openstack-db` and a
   Memcached of its own, and a client pod on the dizzy image beside them.
3. For each of the four Keystone-only profiles of
   `tests/load/keystone-pressure/`, it runs the profile against both
   Keystones with the same seed, one after the other, and compares the two run
   records with `dizzy keystone report --compare`.
4. It copies the records and comparisons out, writes `summary.md` and
   appends it to the job summary.

The leg fails when a deployment, a run or a comparison fails, never on a
latency delta. A leg whose Keystone image the pull request did not change
compares `main`'s image with itself, and its deltas are the noise of the
runner. Diagnostics run with `OPERATOR: keystone` on failure, and
`_output/keystone-pressure/<release>/` is uploaded as the
`keystone-pressure-<release>` artifact (30-day retention) with every run
record, the comparison as text, HTML and JSON, and `summary.md`.
`cleanup-e2e-tags` lists the job in its `needs`.

**Path filter:** `images/keystone/**`, `nix/locks/*/keystone/**` and
`patches/keystone/**` (`image_keystone`), and `hack/keystone-pressure-ab.sh`,
`hack/dizzy.sh` and `tests/load/keystone-pressure/**` (the `keystone_pressure`
class). A base image change or a keystone-operator change does not schedule
the job. The `ci:pressure` label asks for it on any pull request, and
`ci:full` forces it on.

### e2e-prometheus

End-to-end kube-prometheus-stack tests using kind cluster, Flux-managed
`kube-prometheus-stack` HelmRelease, and Chainsaw. Pulls the
keystone-operator and horizon-operator images, deploys both alongside the
monitoring stack, and runs two prometheus suites.
`tests/e2e/keystone/prometheus-stack/` verifies HelmRelease readiness, the
kind posture, ServiceMonitor presence, live Prometheus scraping of the
keystone-operator metrics endpoint and the Grafana dashboard.
`tests/e2e/horizon/prometheus-stack/` verifies the horizon-operator
ServiceMonitor in `horizon-system`, that every `horizon-operator` target is
up, and that Prometheus ingested a `controller_runtime_reconcile_total` series
of that job.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs on `pull_request` from this repository (not a fork) only when
`e2e-prometheus == 'true'`, the upstream `build-e2e-images` job succeeded, and no dependency failed or was cancelled.

The `setup-e2e-infra` composite action is invoked with `WITH_PROMETHEUS: "true"`
in its step `env`, which threads through to `hack/deploy-infra.sh` and gates the
`kube-prometheus-stack` overlay (`deploy/overlays/kind/prometheus/`) plus the
post-deploy `enable_operator_servicemonitor` patch (applied to the keystone-operator,
horizon-operator, glance-operator, placement-operator, barbican-operator, ovn-operator,
neutron-operator, cinder-operator and nova-operator HelmReleases). The Deploy operator
and Deploy horizon-operator steps run `hack/ci-deploy-operator.sh` with
`WITH_PROMETHEUS: "true"` in their step `env`,
which adds `--set monitoring.serviceMonitor.enabled=true` to the Helm install command —
without this flag the chart's gated `ServiceMonitor` template renders nothing and the
chainsaw step `servicemonitor-exists` (and the dependent `prometheus-target-up`) cannot
pass. The horizon step sets `NAMESPACE: horizon-system`, where the horizon suite reads
the ServiceMonitor; the script default is `keystone-system`. The kind base
kustomization keeps the keystone-operator and horizon-operator HelmReleases suspended,
so the runtime `kubectl patch` cannot reactively enable the ServiceMonitors, and the
install-time flag is the single source of truth.

`e2e-prometheus` runs with `continue-on-error: false`: the kube-prometheus
stack is deterministic on kind, so any failure is a genuine regression of the
kind-only Quick Start observability story.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `create-kind-cluster` composite action | Clears any cluster a cancelled job left on the runner, then creates the kind cluster (`cobaltcore`) at the kind of `hack/install-test-deps.sh` |
| 3 | `load-e2e-images` composite | Pulls `keystone-operator:dev`, `keystone:2026.1` and `horizon-operator:dev` from GHCR and re-tags them to their canonical local references |
| 4 | `kind load docker-image` | Loads the two operator images and the service image into kind |
| 5 | `setup-e2e-infra` composite action | Installs Flux CLI, test deps, and deploys infra stack with `WITH_PROMETHEUS: "true"` |
| 6 | `hack/ci-deploy-operator.sh` | Installs CRDs and deploys keystone operator via Helm with `WITH_PROMETHEUS: "true"` (gates `--set monitoring.serviceMonitor.enabled=true`) |
| 7 | Deploy horizon-operator | Runs `hack/ci-deploy-operator.sh` with `OPERATOR: horizon`, `NAMESPACE: horizon-system` and `WITH_PROMETHEUS: "true"` |
| 8 | `chainsaw test` | Runs the prometheus E2E suites from `tests/e2e/keystone/prometheus-stack/` and `tests/e2e/horizon/prometheus-stack/` |
| 9 | `hack/ci-dump-diagnostics.sh` (always) | Dumps operator pods, all pods, events, operator logs with `OPERATOR=keystone`, then the horizon-system sections with `OPERATOR=horizon OPERATOR_ONLY=1` |
| 10 | Upload JUnit report | Uploads `_output/reports/` as `e2e-prometheus-junit-report` artifact (14-day retention) |
| 11 | `hack/ci-delete-kind-cluster.sh` (always) | Deletes the kind cluster; a cluster that survives is a warning, never a job failure |

**Path filter:** `tests/e2e/keystone/prometheus-stack/**`,
`tests/e2e/horizon/prometheus-stack/**`, `deploy/overlays/kind/prometheus/**`,
`operators/keystone/dashboards/**`,
`operators/keystone/helm/keystone-operator/templates/servicemonitor.yaml` and
`operators/horizon/helm/horizon-operator/templates/servicemonitor.yaml` (the
`tests_prometheus` class). No Go code change and no other E2E test change schedules the
job, and `ci:full` forces it on.

### e2e-controlplane

Runs the full ControlPlane chain on kind for same-repository pull requests
that select the job. `CONTROLPLANE_OPERATORS=external` suspends the Flux
stack so CI can deploy the operator images under test. The job loads both
service releases for the full-chain upgrade and deploys one replica per
operator to match the kind devstack for the
[node budget check](../testing/controlplane-e2e-tests.md#node-budget-link-6z).

The job runs the full chain first and then the registration, order, health,
security, isolation and deletion suites. Each runs separately on the shared
kind node and writes its own JUnit report. The suites fail if stack
prerequisites are missing. See the
[suite inventory](../testing/controlplane-e2e-tests.md#test-suite-inventory)
for what each suite verifies.

The 540-minute job timeout leaves room for setup, serial suites and a stalled
suite to finish its diagnostics and cleanup. The estimate includes 45 minutes
for setup, 140 for the full-chain ceiling, 235 for other passing suites and up
to 110 for one other stalled suite. Recheck these estimates against CI runs
when changing the suite list or timeouts. The suite budget test checks that
catch and finally scripts pin their timeouts and each suite's ceiling fits
within the job timeout.

The `e2e-controlplane-junit-report` artifact contains the suite results.
`rbac-usage-e2e-controlplane` covers the ControlPlane reconciler against live
service operators. See the [RBAC usage audit](../testing/rbac-usage-audit.md).
The `ci:measure-sizing` label adds the [sizing measurement](#sizing-measurement).

### e2e-controlplane-sso

Runs the `tests/e2e-controlplane-sso/` Chainsaw suite: the end-user SSO
experience — the Horizon websso projection, the login page's SSO choice and
domain dropdown, the websso round trip through the gateway, and LDAP-domain
login. The suite lives outside `tests/e2e/` so the per-CR `e2e-operator` matrix
leg, which runs `tests/e2e/<operator>/` wholesale, does not sweep it up.

**The SSO suite runs in a separate job and cluster.**
The ControlPlane webhook permits one ControlPlane per namespace, and
`openstack-gw` sets `allowedRoutes.namespaces.from: Same` (the operators
do not manage `ReferenceGrant`), so the two suites can share
neither the `openstack` namespace nor the Gateway. Each therefore needs its own
kind cluster.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs only when `e2e-controlplane-sso == 'true'`, the upstream
`build-e2e-images` job succeeded, and no dependency failed or was cancelled.

It mirrors `e2e-controlplane`'s setup with `CONTROLPLANE_NAME: controlplane-sso`
(so the OpenBao bootstrap seeds the per-CR admin-password and Horizon
`SECRET_KEY` paths the chain reads) and additionally loads
`keystone-federation-proxy:dev` into kind, because the suite's ControlPlane CR
pins `services.keystone.federationProxyImage.tag: dev`. The suite needs this tag
to use the image map's selection: the proxy built in this run when the
`image_proxy` filter matches, or the digest behind
`ghcr.io/c5c3/keystone-federation-proxy:latest` otherwise. The filter matches
`images/keystone-federation-proxy/**`, the flake inputs, `nix/lib/**` or the
build script; `build-e2e-images` tags the proxy `:dev`.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `create-kind-cluster` composite action | Clears any cluster a cancelled job left on the runner, then creates the kind cluster (`cobaltcore`) at the kind of `hack/install-test-deps.sh` |
| 3 | `load-e2e-images` composite | Restores `keystone-operator:dev`, `c5c3-operator:dev`, `horizon-operator:dev`, `keystone-federation-proxy:dev`, `keystone:2026.1`, `horizon:2026.1` from GHCR |
| 4 | `kind load docker-image` | Loads the six images into kind |
| 5 | `setup-e2e-infra` composite action | Deploys infra with `WITH_CONTROLPLANE=true CONTROLPLANE_OPERATORS=external CONTROLPLANE_NAME=controlplane-sso WITH_CONTROLPLANE_CR=false` |
| 5a | Start the sizing measurement *(`ci:measure-sizing` only)* | Starts the background watch of [Sizing measurement](#sizing-measurement); step 5 then also carries `WITH_VPA` |
| 6 | `hack/ci-deploy-korc.sh` | Applies K-ORC CRDs + controller at the pinned commit; runs with `GITHUB_TOKEN` so the clone from `github.com` is authenticated, since GitHub can answer an anonymous clone from the runners' git 2.43 with a 401 challenge (the header comment of `hack/ci-deploy-korc.sh` has the details) |
| 7 | [`deploy-keystone-controlplane-operators`](#composite-action-tests-deploy-keystone-controlplane-operators) composite action | Deploys the keystone-operator and the horizon-operator into `keystone-system` and `horizon-system`, installs the Glance and Placement CRDs the c5c3-operator watches (their operators stay undeployed), then deploys the c5c3-operator into `c5c3-system` |
| 8 | `chainsaw test` | Runs `tests/e2e-controlplane-sso/` with `E2E_REQUIRE_CONTROLPLANE_STACK=true` |
| 8a | Collect the sizing measurement (always) *(`ci:measure-sizing` only)* | Stops the watch and writes the report |
| 8b | Upload the sizing measurement (always) *(`ci:measure-sizing` only)* | Uploads `_output/sizing/` as `sizing-e2e-controlplane-sso` (14-day retention) |
| 9 | `hack/ci-dump-diagnostics.sh` (always) | Dumps diagnostics with `OPERATOR=c5c3` |
| 10 | Upload JUnit report | Uploads `_output/reports/` as `e2e-controlplane-sso-junit-report` (14-day retention) |
| 11 | `hack/ci-delete-kind-cluster.sh` (always) | Deletes the kind cluster; a cluster that survives is a warning, never a job failure |

**Path filter:** `operators/c5c3/**` (`c5c3`) and `tests/e2e-controlplane-sso/**` (the
`tests_controlplane_sso` class). The `ci:controlplane` and `ci:measure-sizing` labels
also schedule the job, and `ci:full` forces it on. No other Go code change or E2E test
change schedules it. The job pulls `c5c3-operator:dev` from the image map: built in this
run when `operators/c5c3/**` changed, and otherwise the digest behind
`ghcr.io/c5c3/c5c3-operator:latest`, so both dev images exist even for a
full-chain-test-only change.

### e2e-autoscaling

Runs the `tests/e2e-autoscaling/` Chainsaw suite on a full ControlPlane with
metrics-server and the VerticalPodAutoscaler: token load scales Keystone from
one pod to its HPA maximum and back, the PodDisruptionBudget admits an eviction
at the minimum, every database-backed API fits its SQL connection cap at its HPA
maximum, and the operators create the VerticalPodAutoscalers the ControlPlane
opts into. See
[e2e-autoscaling](../testing/controlplane-e2e-tests.md#e2e-autoscaling) for
what each step asserts. The suite lives outside `tests/e2e/`, so neither the
`e2e-operator` legs nor `make e2e` sweep it up, and the job brings up a kind
cluster of its own: the ControlPlane webhook permits one ControlPlane per
namespace, and no other ControlPlane job deploys metrics-server and the VPA
unconditionally.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs only when `e2e-autoscaling == 'true'`, the upstream
`build-e2e-images` job succeeded, and no dependency failed or was cancelled.
Forked pull requests skip it, as they do every job that pulls the E2E images.

The `setup-e2e-infra` composite action threads `WITH_METRICS_SERVER` from the
step `env` to `hack/deploy-infra.sh`, which deploys the kind metrics-server
overlay (`deploy/overlays/kind/metrics-server/`) the HPAs read their CPU utilization
from. It threads `WITH_VPA: "true"` the same way, which deploys the kind VPA
overlay (`deploy/overlays/kind/vpa/`): the operators need its VerticalPodAutoscaler CRD
to create the opt-in VPAs, and its recommender answers the Northbound
database's VPA, which step 5 of the suite waits for. The job passes
`CONTROLPLANE_NAME: cp-autoscaling`, so the OpenBao bootstrap seeds the
admin-password path of the suite's ControlPlane, and opts into NFS and the
shared broker as `e2e-controlplane` does.

`timeout-minutes: 205` covers about 40 minutes of bring-up, as
`e2e-controlplane` estimates it, plus the suite's 160-minute ceiling (the sum
of its step, catch and cleanup timeouts) and a few minutes of margin. Both terms
are estimates to confirm against the first green run.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `create-kind-cluster` composite action | Clears any cluster a cancelled job left on the runner, then creates the kind cluster (`cobaltcore`) at the kind of `hack/install-test-deps.sh` |
| 3 | `hack/ci-resolve-ovn-version.sh` | Exports `OVN_VERSION` from the pin in `images/ovn/source.json` |
| 4 | `load-e2e-images` composite | Restores the ten operator `:dev` images, the `keystone`, `glance`, `placement`, `barbican`, `neutron`, `cinder` and `nova` images at `2026.1`, `ovn:${OVN_VERSION}` and `tempest:2026.1` |
| 5 | `kind load docker-image` | Loads the nineteen images into kind |
| 6 | `setup-e2e-infra` composite action | Deploys infra with `WITH_CONTROLPLANE=true CONTROLPLANE_OPERATORS=external CONTROLPLANE_NAME=cp-autoscaling WITH_CONTROLPLANE_CR=false WITH_NFS=true WITH_MESSAGING=true WITH_METRICS_SERVER=true WITH_VPA=true` |
| 7 | `hack/ci-deploy-korc.sh` | Applies K-ORC CRDs + controller at the pinned commit, with `GITHUB_TOKEN` |
| 8 | `hack/ci-deploy-operator.sh` ×10 | Deploys the keystone, horizon, glance, placement, barbican, ovn, neutron, cinder, nova and c5c3 operators, in `e2e-controlplane`'s order |
| 9 | `chainsaw test` | Runs `tests/e2e-autoscaling/` |
| 10 | `hack/ci-dump-diagnostics.sh` (always) | Dumps diagnostics with `OPERATOR=c5c3`, then with `OPERATOR_ONLY=1` for keystone, glance, placement, barbican, neutron, cinder and nova |
| 11 | Upload JUnit report | Uploads `_output/reports/` as `e2e-autoscaling-junit-report` (14-day retention) |
| 12 | `hack/ci-delete-kind-cluster.sh` (always) | Deletes the kind cluster; a cluster that survives is a warning, never a job failure |

**Path filter:** the shared ControlPlane triggers (`FILTER_c5c3` or the
`ci:controlplane` label) plus `tests_autoscaling`: `tests/e2e-autoscaling/**`,
`deploy/overlays/kind/metrics-server/**`, `deploy/overlays/kind/vpa/**`,
`internal/common/deployment/builders.go`,
`internal/common/deployment/hpa_flow.go` and
`internal/common/deployment/vpa_flow.go`. `ci:full` and a `v*` tag force it on,
and a labeled no-op resolves it to `false`.

### e2e-external-keystone

Runs the `tests/e2e/c5c3/external-keystone/` Chainsaw suite: an External-mode
`ControlPlane` driven against a plain Keystone the operator does **not** own. The
suite brings up its own operator-free, SQLite-backed Keystone fixture in a
separate namespace, then drives four External `ControlPlane`s against it and
asserts the whole adoption contract — convergence with zero
MariaDB/Memcached/Keystone children, admin and catalog imports, the application
credential minted against the external API and round-tripped through OpenBao, no
catalog pollution (compared against a pre-recorded inventory), service-account
usability and rotation, out-of-band password rotation and drift detection, the
`endpoint_type` failure detection, the wrong-password and ambiguous-catalog
negative paths, and zero-blast-radius deletion.

**The external ControlPlane suite runs in a separate job and cluster.** The
ControlPlane webhook permits one ControlPlane per namespace, and this suite
stands up a wholly different infrastructure shape (a plain, operator-free
Keystone fixture plus four External ControlPlanes, none provisioning
MariaDB/Memcached), so it needs its own kind cluster.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs only when `e2e-external-keystone == 'true'`, the upstream
`build-e2e-images` job succeeded, and no dependency failed or was cancelled.

It mirrors `e2e-controlplane`'s setup with `WITH_CONTROLPLANE: "true"`,
`CONTROLPLANE_OPERATORS: external`, and `WITH_CONTROLPLANE_CR: "false"`, but
leaves `CONTROLPLANE_NAME` at its default: the OpenBao bootstrap only seeds the
managed-mode admin-password path, which the External ControlPlanes — in their own
namespaces, authenticating from user-supplied Secrets — never read, and the suite
asserts their own per-CR OpenBao paths are never-seeded. It loads the
`keystone:2026.1` and `tempest:2026.1` service images (but **not** `horizon:2026.1`
— External mode never runs a Horizon workload; the horizon-operator is deployed
only for its CRD) and runs with `E2E_REQUIRE_CONTROLPLANE_STACK: "true"` so a
broken deployment fails the build instead of the suite skipping. It deploys its
operators through the
[`deploy-keystone-controlplane-operators`](#composite-action-tests-deploy-keystone-controlplane-operators)
composite action, as `e2e-controlplane-sso` does.

**Path filter:** `operators/c5c3/**` (`c5c3`) and `tests/e2e/c5c3/external-keystone/**`
(the `tests_external_keystone` class). The `ci:controlplane` label also schedules the
job, and `ci:full` forces it on.

### e2e-multicluster

Runs the `tests/e2e-multicluster/placed-services/` Chainsaw suite across two
kind clusters. The target cluster `cobaltcore-target` runs the infrastructure
and no operator. The management cluster `cobaltcore-mgmt` runs the keystone,
barbican, ovn and neutron operators and no infrastructure. The suite creates a
`Keystone`, a `Barbican` with its `BarbicanSecretStore`, an `OVNCentral` and a
`Neutron` on the management cluster and asserts that their children exist on
the target. It also runs an `OVNChassis` and a `NeutronMetadataAgent` on the
management cluster against the `OVNCentral` placed on the target. The operators
reach the target only through a kubeconfig that carries the ServiceAccount
token of the `target-cluster-access` chart, so a verb the chart does not grant
shows up as a CR that never reaches `Ready`. The suite lives outside
`tests/e2e/`: every suite there runs against one cluster, and `make e2e` sweeps
that tree.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs on `pull_request` events when the `e2e-multicluster` output
of `changes` is `true`, the pull request does not come from a fork
(`github.event.pull_request.head.repo.fork != true`), `build-e2e-images` ended
with `success`, and no job in `needs` ended with `failure` or `cancelled`.
`always()` lets the job start when the Go jobs in `needs` were skipped.
**Permissions:** `contents: read`, `packages: read`

The job runs on `self-hosted` with `timeout-minutes: 90` and
`continue-on-error: false`. Its `env` sets `TARGET_CLUSTER: cobaltcore-target`,
the registration name the suite's fixtures reference, and
`MGMT_CLUSTER: cobaltcore-mgmt`. The job leaves `BARBICAN_SECRET_STORE_GRANTS`
unset, as `e2e-controlplane` does: the variable renders the operator's local
TokenRequest Role, and a placed store gets its provisioner token on the target
cluster, through the chart's grant there. `cleanup-e2e-tags` lists the job in
its `needs`.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `Create target kind cluster` | `create-kind-cluster` composite action with `config: hack/kind-config.yaml` and `cluster-name: ${{ env.TARGET_CLUSTER }}`. Only the target takes the kind config with its host ports |
| 3 | `Resolve OVN version` | Writes `OVN_VERSION` to `$GITHUB_ENV` from `hack/ci-resolve-ovn-version.sh`, which reads the pin in `images/ovn/source.json` |
| 4 | `Load E2E images` | `load-e2e-images` composite action with the `image-map` output of `build-e2e-images`. Pulls eight images: `keystone-operator`, `barbican-operator`, `ovn-operator` and `neutron-operator` at `:dev`, `keystone`, `barbican` and `neutron` at `2026.1`, and `ovn:${{ env.OVN_VERSION }}` |
| 5 | `Load service images into the target cluster` | `kind load docker-image` for `keystone:2026.1`, `barbican:2026.1`, `neutron:2026.1` and the OVN image into `cobaltcore-target`. The OVN image is a service image here: the databases and northd of the placed `OVNCentral` run on the target |
| 6 | `Setup target-cluster infrastructure` | `setup-e2e-infra` composite action with `INFRA_ONLY: "true"`, `CLUSTER_NAME: ${{ env.TARGET_CLUSTER }}` and `WITH_OVN_KERNEL_MODULES: "true"`. With `INFRA_ONLY=true`, `hack/deploy-infra.sh` suspends every CobaltCore OpenStack operator HelmRelease and scales its Deployment to zero. The chassis runs on the management cluster, but the `openvswitch` and `geneve` modules load into the host kernel that both kind clusters share |
| 7 | `Create the management cluster` | `hack/deploy-mgmt-cluster.sh` with `CLUSTER_NAME: ${{ env.MGMT_CLUSTER }}`. The script creates a kind cluster without a config file, so the two clusters never contend for a host port. It installs flux-operator and cert-manager, applies the Flux releases whose CRDs the operators' watches need, and installs the rabbitmq-cluster-operator. It installs no CobaltCore OpenStack operator and leaves the `kubectl` context on the new cluster |
| 8 | `Load operator and datapath images into the management cluster` | `kind load docker-image` for the four operator images at `:dev`, the OVN image and `neutron:2026.1` into `cobaltcore-mgmt`. The DaemonSets of the suite's `OVNChassis` and `NeutronMetadataAgent` run on this cluster |
| 9 | `Deploy keystone-operator` | `hack/ci-deploy-operator.sh` with `OPERATOR: keystone`, `IMAGE_REPO: ${{ env.IMAGE_PREFIX }}/keystone-operator` and `NAMESPACE: keystone-system` |
| 10 | `Deploy barbican-operator` | The same script with `OPERATOR: barbican`, `IMAGE_REPO: ${{ env.IMAGE_PREFIX }}/barbican-operator` and `NAMESPACE: barbican-system` |
| 11 | `Deploy ovn-operator` | The same script with `OPERATOR: ovn`, `IMAGE_REPO: ${{ env.IMAGE_PREFIX }}/ovn-operator` and `NAMESPACE: ovn-system`. No other operator in the job writes a StatefulSet or a PersistentVolumeClaim to the target, so this one exercises those two grants of the chart |
| 12 | `Deploy neutron-operator` | The same script with `OPERATOR: neutron`, `IMAGE_REPO: ${{ env.IMAGE_PREFIX }}/neutron-operator` and `NAMESPACE: neutron-system`. It follows the ovn-operator, which installs the `OVNCentral` CRD |
| 13 | `Install the target-cluster-access chart on the target` | `helm install` of `deploy/bases/target-cluster-access` as the release `target-cluster-access` in the namespace `c5c3-access`, with `--kube-context "kind-$TARGET_CLUSTER"`, `--create-namespace`, `--set 'namespaces={openstack}'` and `--set createNamespaces=false`. The `openstack` namespace already exists from step 6 |
| 14 | `Register the target cluster` | Reads the token from the Secret `target-cluster-access-token` in `c5c3-access`, with up to 30 tries 2 seconds apart, and fails with an `::error::` when it stays empty. Builds a kubeconfig from that token, the Secret's `ca.crt` and the server URL of `kind get kubeconfig --internal`. On the management cluster it creates the namespace `c5c3-clusters` and the Secret `cobaltcore-target` with the keys `kubeconfig` and `namespaces=openstack`, and labels the Secret `sigs.k8s.io/multicluster-runtime-kubeconfig=true` |
| 15 | `Write the chainsaw kubeconfig for the target cluster` | Writes the admin kubeconfig of the target to `_output/cobaltcore-target.kubeconfig`. Chainsaw asserts on the target with it. The operators read the registration Secret of step 14 |
| 16 | `Run the two-cluster E2E suite` | Creates `_output/reports`, switches the `kubectl` context to `kind-$MGMT_CLUSTER` and runs `make e2e-multicluster`. The target checks that a cluster answers, that the Secret `cobaltcore-target` exists in `c5c3-clusters` and that the chainsaw kubeconfig exists. Then it runs `chainsaw test --config tests/e2e-multicluster/chainsaw-config.yaml tests/e2e-multicluster/` |
| 17 | `Dump diagnostic info (management cluster)` | `always()`: switches to `kind-$MGMT_CLUSTER` and runs `hack/ci-dump-diagnostics.sh` with `OPERATOR: keystone` |
| 18 | `Dump diagnostic info (target cluster)` | `always()`: switches to `kind-$TARGET_CLUSTER` and runs the script without `OPERATOR`. The target runs the infrastructure and nothing else, so the script's infrastructure section is the whole dump |
| 19 | `Upload JUnit report` | `always()`: `actions/upload-artifact@v7` uploads `_output/reports/` as `e2e-multicluster-junit-report` (`retention-days: 14`) |
| 20 | `Delete kind cluster` | `always()`: runs `hack/ci-delete-kind-cluster.sh`, which covers both clusters without their names. It never fails the job |

`tests/e2e-multicluster/chainsaw-config.yaml` sets `parallel: 1` and an `assert`
timeout of `300s`, and writes the JUnit report to `_output/reports`.

**Path filter:** `tests/e2e-multicluster/**` and `deploy/bases/target-cluster-access/**` (the
`tests_multicluster` class), or the `ci:multicluster` label.
`hack/ci-resolve-changes.sh` reads no operator class and no image class for this
flag, so a change to one of the four operators alone does not schedule the job.
`ci:full` forces the flag on, and a labeled no-op resolves it to `false`.

### e2e-orders-multicluster

Runs the `tests/e2e-orders-multicluster/orders/` Chainsaw suite across two kind
clusters. The target cluster `cobaltcore-target` is bare: it carries the
`target-cluster-access` chart and the two tenant namespaces `orders-tenant` and
`orders-outsider`, and runs no infrastructure. The management cluster carries
the infrastructure, K-ORC, the keystone-operator and the c5c3-operator. The
suite applies the seven order kinds on the target, and Jobs there use every
Secret the c5c3-operator delivers beside the orders, with the addresses the
suite's plane publishes on NodePorts of the management node. The registration
Secret lists the tenant namespaces under its `assignedNamespaces` key, so the
keystone-operator engages the same target with a cache on `openstack` alone
(see [Registering a target cluster](../target-clusters.md#registering-a-target-cluster)),
and a step after the suite fails the job on a forbidden LIST of the
keystone-operator in a tenant namespace.
The suite's plane publishes Keystone over plain http and carries no gateway.
The job deploys two operators where `e2e-controlplane` deploys ten, which is
why the suite runs in a job of its own.

**Dependencies:** `needs: [changes, lint, shellcheck, test, test-integration, verify-codegen, chainsaw-lint, build-e2e-images]`
**Condition:** Runs on `pull_request` events when the `e2e-orders-multicluster`
output of `changes` is `true`, the pull request does not come from a fork
(`github.event.pull_request.head.repo.fork != true`), `build-e2e-images` ended
with `success`, and no job in `needs` ended with `failure` or `cancelled`.
`always()` lets the job start when the Go jobs in `needs` were skipped.
**Permissions:** `contents: read`, `packages: read`

The job runs on `self-hosted` with `timeout-minutes: 110` and
`continue-on-error: false`. The wall is about 25 minutes of bring-up plus the
suite's ceiling of 75 minutes (exec 45m, catch 5m, finally 15m, cleanup 10m),
rounded up, and is to be confirmed against the first green run. Its `env` sets
`OPERATOR_REPLICAS: "1"`, as `e2e-controlplane` does, and
`TARGET_CLUSTER: cobaltcore-target`, the registration name the suite's plane
references. `cleanup-e2e-tags` lists the job in its `needs`.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `Create target kind cluster` | `create-kind-cluster` composite action with `cluster-name: ${{ env.TARGET_CLUSTER }}` and no `config`, so the bare target takes no host port |
| 3 | `Create kind cluster` | The same action with `config: hack/kind-config.yaml` and `cluster-name: ${{ env.KIND_CLUSTER }}`. Created second, so the `kubectl` context ends on the management cluster |
| 4 | `Load E2E images` | `load-e2e-images` composite action with the `image-map` output of `build-e2e-images`. Pulls four images: `keystone-operator` and `c5c3-operator` at `:dev`, `keystone` and `tempest` at `2026.1` |
| 5 | `Load images into kind` | `kind load docker-image` for `keystone-operator:dev`, `c5c3-operator:dev` and `keystone:2026.1` into the management cluster, and for `keystone:2026.1` and `tempest:2026.1` into `cobaltcore-target`, where the suite's verify Jobs run |
| 6 | `Setup E2E infrastructure` | `setup-e2e-infra` composite action with `WITH_CONTROLPLANE: "true"`, `CONTROLPLANE_OPERATORS: external`, `CONTROLPLANE_NAME: controlplane-keystone` and `WITH_CONTROLPLANE_CR: "false"`. The suite's plane brings its own bus, and the RabbitMQ operators are part of the base stack, so the job sets no `WITH_MESSAGING` |
| 7 | `Install CRDs watched by the c5c3-operator` | `kubectl apply -f` of the keystone, horizon, glance and placement chart CRDs, and `hack/ci-deploy-korc.sh` with `GITHUB_TOKEN`, as the c5c3 entry of `e2e-operator` does |
| 8 | `Deploy keystone-operator` | `hack/ci-deploy-operator.sh` with `OPERATOR: keystone`, `IMAGE_REPO: ${{ env.IMAGE_PREFIX }}/keystone-operator` and `NAMESPACE: keystone-system` |
| 9 | `Deploy c5c3-operator` | The same script with `OPERATOR: c5c3`, `IMAGE_REPO: ${{ env.IMAGE_PREFIX }}/c5c3-operator` and `NAMESPACE: c5c3-system` |
| 10 | `Create the assigned namespaces on the target` | `kubectl --context "kind-$TARGET_CLUSTER" create namespace` for `orders-tenant` and `orders-outsider`. The chart creates no assigned namespace |
| 11 | `Install the target-cluster-access chart on the target` | `helm install` of `deploy/bases/target-cluster-access` as the release `target-cluster-access` in the namespace `c5c3-access`, with `--kube-context "kind-$TARGET_CLUSTER"`, `--create-namespace`, `--set 'namespaces={openstack}'` and `--set 'assignedNamespaces={orders-tenant,orders-outsider}'`. The default `createNamespaces=true` creates `openstack`, which the bare target lacks |
| 12 | `Register the target cluster` | The registration of `e2e-multicluster`: the token and `ca.crt` of the Secret `target-cluster-access-token`, the server URL of `kind get kubeconfig --internal`, and on the management cluster the namespace `c5c3-clusters` and the Secret `cobaltcore-target` with the keys `kubeconfig`, `namespaces=openstack` and `assignedNamespaces=orders-tenant,orders-outsider`, labelled `sigs.k8s.io/multicluster-runtime-kubeconfig=true` |
| 13 | `Wait for both operators to engage the target` | Reads the logs of the keystone-operator in `keystone-system` and of the c5c3-operator in `c5c3-system` every 5 seconds, for up to 180 seconds, until each holds a `cluster engaged` line for `cobaltcore-target`, and fails with an `::error::` otherwise. Engagement waits for no informer the controllers start on the target, so the step proves the engagement alone; step 16 checks the keystone-operator's scope |
| 14 | `Write the chainsaw kubeconfig for the target cluster` | Writes the admin kubeconfig of the target to `_output/cobaltcore-target.kubeconfig`. Chainsaw reaches the target with it. The operators read the registration Secret of step 12 |
| 15 | `Run the orders two-cluster E2E suite` | Creates `_output/reports`, switches the `kubectl` context to `kind-${KIND_CLUSTER}` and runs `make e2e-orders-multicluster` with `E2E_REQUIRE_CONTROLPLANE_STACK: "true"`. The target checks that a cluster answers, that the ControlPlane stack is installed, that the Secret `cobaltcore-target` exists in `c5c3-clusters` and that the chainsaw kubeconfig exists. Then it runs `chainsaw test --config tests/e2e-orders-multicluster/chainsaw-config.yaml tests/e2e-orders-multicluster/` |
| 16 | `Check the keystone-operator never lists an assigned namespace` | Reads the keystone-operator's logs in `keystone-system` after the suite, when its informers on the target have long run their first LIST, and fails with an `::error::` on a `forbidden` line that names `orders-tenant` or `orders-outsider`. A service operator whose cache spanned an assigned namespace would LIST there, where the chart grants it nothing |
| 17 | `Dump diagnostic info (management cluster)` | `always()`: switches to `kind-${KIND_CLUSTER}` and runs `hack/ci-dump-diagnostics.sh` with `OPERATOR: c5c3` |
| 18 | `Dump diagnostic info (target cluster)` | `always()`: switches to `kind-$TARGET_CLUSTER` and runs the script without `OPERATOR` |
| 19 | `Upload JUnit report` | `always()`: `actions/upload-artifact@v7` uploads `_output/reports/` as `e2e-orders-multicluster-junit-report` (`retention-days: 14`) |
| 20 | `Delete kind cluster` | `always()`: runs `hack/ci-delete-kind-cluster.sh`, which covers both clusters. It never fails the job |

`tests/e2e-orders-multicluster/chainsaw-config.yaml` sets `parallel: 1` and an
`assert` timeout of `300s`, and writes the JUnit report
`chainsaw-orders-multicluster-report` to `_output/reports`.

**Path filter:** `tests/e2e-orders-multicluster/**` and `deploy/bases/target-cluster-access/**`
(the `tests_orders_multicluster` class), `operators/c5c3/**` (the `c5c3` class,
which schedules the ControlPlane jobs too), or the `ci:controlplane` or
`ci:multicluster` label. A change to the keystone-operator or a shared Go change
alone does not schedule the job. `ci:full` forces the flag on, and a labeled
no-op resolves it to `false`.

### tempest

Tempest API integration tests. Deploys services into a kind
cluster and runs the OpenStack Tempest test suite against them. Uses a release matrix to validate each OpenStack release independently, with per-release Tempest
configuration, Keystone CRs, and K8s service names. Pulls pre-built images from
GHCR (run-scoped tag) via the `load-e2e-images` composite action.

The figure shows the test bed of one job: Tempest runs in a container on the
runner host and reaches the Services through port-forwards, and the seed Jobs
run inside the cluster.
[Data Flow (CI End-to-End)](../testing/tempest-test-infrastructure.md#data-flow-ci-end-to-end)
lists the commands of a job in order.

![The test bed of one tempest job in CI. On the runner host, the step Run Tempest API tests runs hack/ci-run-tempest.sh. The script reads the admin password from the Secret keystone-admin in the namespace openstack of the kind cluster, starts one kubectl port-forward per Service on localhost and, once every port answers, starts the Tempest container with docker run on the host network. The container mounts the directory with the rendered tempest.conf and the test lists at /etc/tempest and the output directory at /output. It calls the APIs over plain http: --add-host points the cluster DNS names of the Services at 127.0.0.1, where the forwards listen. Every job forwards the Keystone Service on port 5000. Depending on the service under test, further forwards reach Glance on 9292, Barbican on 9311, Neutron on 9696, Cinder on 8776, Nova on 8774, the noVNC proxy on 6080 and Placement on 8778. Inside the cluster, seed Jobs run the same Tempest image and call the APIs by their cluster DNS names: a catalog set-up Job, an image seed Job, a flavor seed Job, for Barbican a policy check Job and, for Neutron, an external-network Job.](../../diagrams/test-tempest-bed.svg)

**Dependencies:** `needs: [changes, build-e2e-images, e2e-infra, e2e-operator, e2e-chaos, e2e-prometheus]`
**Condition:** Runs on `pull_request` from this repository (not a fork) only when `tempest == 'true'`, `build-e2e-images` succeeded, and no other E2E job failed or was cancelled; tempest is the last E2E job in the chain. Without a label it runs for a change to its own sources, and the matrix is narrowed to the services whose configuration changed.
**Permissions:** `contents: read`, `packages: read` (required for GHCR pull).

**Matrix strategy:** the workflow holds no list of legs.
`hack/ci-generate-tempest-matrix.sh` runs in the `changes` job and crosses
`ALL_TEMPEST_SERVICES=(keystone glance barbican neutron cinder nova)` with every
`releases/<version>/` directory, writing the result to the `tempest-releases`
output the `tempest` job of `ci.yaml` passes to `ci-tempest.yaml` as its
`matrix` input, read as `matrix: ${{ fromJson(inputs.matrix) }}`.
Two releases and six services make twelve legs, and one `keystone-upgrade`
entry for the newest transition makes thirteen. A service without a
`tests/tempest/<service>-<slug>` configuration directory fails the generator.
`TEMPEST_SERVICES`, set from the change resolver, narrows the emitted entries to
the services a pull request touches; the directory check still covers all six.

Every entry carries `service`, `release`, `config-dir`, `cr-name` and
`service-k8s-name`, and `service-k8s-name` equals `cr-name` (the Keystone
identity CR the job waits on and port-forwards). Non-keystone entries add
`<service>-cr-name` for the service CR of the leg. The neutron entries also
carry `ovn-cr-name` and `tempest-concurrency: "2"`. The cinder and nova entries
name the compute stack their legs bring up. Both carry `ovn-cr-name`,
`neutron-cr-name`, `placement-cr-name`, `glance-cr-name` and
`tempest-concurrency: "2"`; the cinder entries add `nova-cr-name`, which on a
nova entry is the leg's own service CR. Steps read them as `matrix.release`,
`matrix.config-dir`, `matrix.cr-name` and so on. The `keystone-upgrade` entry
carries the five keys of the newest release's `keystone` entry plus
`upgrade-from`, the second-newest release, which the leg deploys before it
upgrades the Keystone in place to `release`. For the names each leg ends up
with, see
[Tempest Test Infrastructure](../testing/tempest-test-infrastructure.md).

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `actions/setup-go@v7` | Sets up Go with `go-version-file: go.work` |
| 3 | `create-kind-cluster` composite action | Clears any cluster a cancelled job left on the runner, then creates the kind cluster (`cobaltcore`) at the kind of `hack/install-test-deps.sh` |
| 4 | Resolve OVN version | `hack/ci-resolve-ovn-version.sh` writes `OVN_VERSION` to `$GITHUB_ENV`; `images/ovn/source.json` holds the pin |
| 5 | `load-e2e-images` composite action | Pulls run-scoped GHCR tags and re-tags to canonical local refs, filling every `<op>-operator:dev` ref from the coverage-instrumented `<op>-operator:cover` image (`operator-variant: cover`, also on the glance and barbican load steps; see [Operator coverage](#operator-coverage)); the neutron leg also pulls `neutron-operator:dev`, `neutron:<release>`, `ovn-operator:dev` and `ovn:<OVN_VERSION>`; the nova and cinder legs pull the four compute-stack operator images plus `neutron:<release>`, `placement:<release>`, `nova:<release>` and `ovn:<OVN_VERSION>` |
| 6 | `kind load docker-image` | Loads keystone operator and service images into kind; on the keystone-upgrade leg `keystone:<release>` is the image the upgrade moves to |
| 6a | `kind load docker-image` *(keystone-upgrade leg only)* | Loads `keystone:<upgrade-from>`, which step 5 pulled on that leg; without it the node would pull the published tag and upgrade main's image |
| 7 | `kind load docker-image` *(neutron leg only)* | Loads the two operator images, the neutron and OVN service images, and the tempest image the catalog and external-network Jobs run in-cluster |
| 8 | `kind load docker-image` *(nova and cinder legs)* | Loads the eight compute-stack refs both legs share in one call, so the layers the service images and the operator images each share are saved and imported once; each leg's glance pair and tempest image come from a step above, the cinder leg's from its own and the nova leg's from the glance one |
| 9 | `setup-e2e-infra` composite action | Installs Flux CLI, test deps, and deploys infra stack. `WITH_MESSAGING` is set on the cinder and nova legs, `WITH_NFS` on the cinder leg and `WITH_OVN_KERNEL_MODULES` on the nova leg |
| 9a | Start the sizing measurement *(`ci:measure-sizing` only)* | Starts the background watch of [Sizing measurement](#sizing-measurement); step 9 then also carries `WITH_VPA` |
| 10 | `hack/ci-deploy-operator.sh` | Installs CRDs and deploys operator via Helm; the job-level `E2E_COVERAGE: "true"` gives this operator and those of steps 11 and 12 a coverage counter volume and `GOCOVERDIR` |
| 11 | `hack/ci-deploy-operator.sh` ×2 *(neutron, nova and cinder legs)* | Deploys the ovn-operator into `ovn-system` and the neutron-operator into `neutron-system`; a Neutron never reaches Ready without a live OVNCentral, and all three legs run one |
| 12 | `hack/ci-deploy-operator.sh` ×2 *(nova and cinder legs)* | Deploys the placement- and nova-operator, each into its own `<op>-system` Namespace; the glance-, ovn- and neutron-operator both legs also need come from the steps above |
| 13 | Deploy Keystone CR *(every leg but keystone-upgrade)* | Applies `matrix.config-dir/00-keystone-cr.yaml` and waits for `matrix.cr-name` Ready |
| 13a | Deploy Keystone CR at the previous release *(keystone-upgrade leg only)* | Applies `matrix.config-dir/00-keystone-cr.yaml` with `spec.image.tag` set to `matrix.upgrade-from` by `yq` `strenv()`, waits 300 s for Ready and 60 s for `status.installedRelease` to read `upgrade-from`; any other value fails the step, because Tempest would then test a fresh database |
| 13b | Upgrade Keystone to the leg's release *(keystone-upgrade leg only)* | Patches `spec.image.tag` to `matrix.release`, waits 600 s for `status.installedRelease` to follow and 60 s for the `<cr>-db-expand`, `<cr>-db-migrate` and `<cr>-db-contract` Jobs. It then polls 300 s for the `<cr>-schema-check` Job to run at `:<release>` and waits 300 s for it to complete, 300 s for Ready and 300 s for the rollout, then checks that the Deployment's image ends in `:<release>`. The status write that moves `installedRelease` reports Ready before the operator re-runs `<cr>-db-sync` and `<cr>-schema-check` (`keystone-manage db_sync --check`) at the new image, so only a Ready after that check covers the upgraded schema |
| 14 | Bootstrap network catalog *(neutron leg only)* | Applies `matrix.config-dir/01-catalog-setup-job.yaml` and waits 300 s for the `neutron-tempest-catalog-setup` Job to complete |
| 15 | Deploy OVNCentral *(neutron leg only)* | Applies `02-messaging-secret.yaml` and `03-ovncentral-cr.yaml`, waits 300 s for `ovncentral/ovn-neutron-tempest-<slug>` Ready |
| 16 | Deploy Neutron CR *(neutron leg only)* | Applies `04-neutron-cr.yaml`, waits 600 s for `matrix.neutron-cr-name` Ready |
| 16a | Create the external network for Tempest *(neutron leg only)* | Applies `05-external-network-job.yaml`, waits 300 s for the `neutron-tempest-external-network` Job and prints its log. The Job creates the flat external network `tempest-public` on `physnet1` and its subnet `203.0.113.0/24` for the router, floating-IP and external-network suites, then prints the network's flags and the extension aliases Neutron serves |
| 17 | Bootstrap block-storage catalog *(cinder leg only)* | Applies `matrix.config-dir/01-catalog-setup-job.yaml` and waits 300 s for the `cinder-tempest-catalog-setup` Job, which registers the block-storage, image, compute, placement and network services with their endpoints |
| 18 | Bootstrap compute catalog *(nova leg only)* | Applies `matrix.config-dir/01-catalog-setup-job.yaml` and waits 300 s for the `nova-tempest-catalog-setup` Job, which registers the compute, placement, image and network services with their endpoints |
| 19 | Apply the independent compute-stack CRs *(nova and cinder legs)* | Applies `*-messaging-secret.yaml`, `*-ovncentral-cr.yaml` and `*-placement-cr.yaml`, and waits on nothing. Neither CR has an upstream in this set, so both reconcile through the waits below instead of adding their own after them; the steps that wait on them re-apply the same manifests, which is a no-op. Neutron is omitted because its controller requeues on an error until the OVNCentral publishes its database addresses |
| 20 | Deploy Glance CR *(cinder leg only)* | Applies `02-glance-cr.yaml` and `03-glancebackend-cr.yaml`, waits 300 s for `matrix.glance-cr-name` Ready; the volume tests create volumes from an image and upload volumes back to one |
| 21 | Deploy Cinder CR *(cinder leg only)* | Applies `04-cinderbackend-cr.yaml`, `05-cinderbackupbackend-cr.yaml` and `06-cinder-cr.yaml`, waits 600 s for `matrix.cinder-cr-name` Ready. 600 s, because the Cinder brings up four Deployments and a db-sync Job, and the backends have to be attached before the volume and backup services are projected |
| 22 | Seed the image the volume tests boot from *(cinder leg only)* | Applies `07-image-seed-job.yaml` and waits 300 s for the `cinder-tempest-image-seed` Job; `tempest.conf` pins `[compute] image_ref` to the UUID it creates |
| 23 | Deploy OVNCentral for the compute stack *(nova and cinder legs)* | Applies `*-messaging-secret.yaml` and `*-ovncentral-cr.yaml`, waits 300 s for `ovncentral/<matrix.ovn-cr-name>` Ready |
| 24 | Deploy Neutron CR for the compute stack *(nova and cinder legs)* | Applies `*-neutron-cr.yaml`, waits 600 s for `matrix.neutron-cr-name` Ready |
| 25 | Deploy Placement CR *(nova and cinder legs)* | Applies `*-placement-cr.yaml`, waits 300 s for `matrix.placement-cr-name` Ready; the Nova claims its inventory there |
| 26 | Deploy Glance CR for the nova leg *(nova leg only)* | Applies `06-glance-cr.yaml` and `07-glancebackend-cr.yaml`, waits 300 s for `matrix.glance-cr-name` Ready |
| 27 | Seed the images the compute tests boot from *(nova leg only)* | Applies `08-image-seed-job.yaml` and waits 300 s for the `nova-tempest-image-seed` Job; `tempest.conf` pins `[compute] image_ref` and `image_ref_alt` to the two UUIDs it creates |
| 28 | Deploy Nova CR *(nova and cinder legs)* | Applies `*-metadata-secret.yaml` and `*-nova-cr.yaml`, waits 900 s for `matrix.nova-cr-name` Ready. 900 s, because the eight MariaDB CRs and the six `nova-manage` runs of the db-sync put Ready about 8 minutes after the apply |
| 29 | Deploy the fake compute *(nova and cinder legs)* | Applies `*-fake-compute.yaml`, waits 300 s for the rollout and runs `tests/e2e/nova/discover-hosts.sh` for the leg's host: `fake-1` on the cinder legs, the kind node's name on the nova legs |
| 30 | Deploy the OVN chassis *(nova leg only)* | Labels the node `openstack.c5c3.io/chassis=true`, applies `12-ovnchassis-cr.yaml`, waits 300 s for `ovnchassis/ovn-<matrix.nova-cr-name>-chassis` Ready; a port binds only to a host with a live chassis |
| 31 | Deploy the metadata agent *(nova leg only)* | Applies `13-neutronmetadataagent-cr.yaml`, waits 300 s for `neutronmetadataagent/neutron-<matrix.nova-cr-name>-agent` Ready; it answers the 169.254.169.254 requests the `metadata_service` tests read back |
| 32 | Seed the flavors *(nova and cinder legs)* | Applies `*-flavor-seed-job.yaml` and waits 300 s for the `<matrix.service>-tempest-flavor-seed` Job; `tempest.conf` pins `[compute] flavor_ref` and `flavor_ref_alt` to the two ids it creates |
| 33 | `hack/ci-run-tempest.sh` | Runs Tempest API tests with `CONFIG_DIR=matrix.config-dir`, `SERVICE_K8S_NAME=matrix.service-k8s-name`, and on the neutron, cinder and nova legs `NEUTRON_K8S_NAME=matrix.neutron-cr-name` (empty elsewhere, which disables the 9696 port-forward). The cinder leg adds `CINDER_K8S_NAME=matrix.cinder-cr-name`, `GLANCE_K8S_NAME=matrix.glance-cr-name` and `TEMPEST_CONCURRENCY=matrix.tempest-concurrency`; the script's optional-target row `Cinder:CINDER_K8S_NAME:8776:/healthcheck` turns the filled name into an 8776 port-forward polled on `/healthcheck`. Both compute-stack legs add `NOVA_K8S_NAME=matrix.nova-cr-name`, whose row `Nova:NOVA_K8S_NAME:8774:/` forwards 8774 and polls `/`, since Nova serves no `/healthcheck`, and `PLACEMENT_K8S_NAME=matrix.placement-cr-name`, whose row forwards 8778 and polls `/` for the same reason — both legs register a placement endpoint in their catalog and declare the service available, so the name has to resolve inside the container; the nova leg also sets `NOVA_CONSOLE_K8S_NAME=<matrix.nova-cr-name>-novncproxy`, whose row forwards 6080 and polls `/vnc_lite.html` for `test_novnc_bad_token`. When `tempest.conf` carries `${NEUTRON_PUBLIC_NETWORK_ID}`, as the neutron configuration does, the script first lists the one external network with a `docker run` of the tempest image and renders its id as `public_network_id`; an empty `NEUTRON_K8S_NAME`, a failed lookup, no network, two networks or a line that is no id stop the step with an `::error::` |
| 34 | Upload Tempest results | Uploads `_output/tempest/` as `tempest-<service>-<release>-results` artifact (14-day retention) |
| 34a | Collect the sizing measurement (always) *(`ci:measure-sizing` only)* | Stops the watch and writes the report, with `MEASURE_LEG=<service>-<release>` |
| 34b | Upload the sizing measurement (always) *(`ci:measure-sizing` only)* | Uploads `_output/sizing/` as `sizing-tempest-<service>-<release>` (14-day retention) |
| 35 | `hack/ci-dump-diagnostics.sh` (always) | Dumps diagnostic info with `OPERATOR=keystone` |
| 36 | `hack/ci-dump-diagnostics.sh` ×5 or ×6 (always) *(nova and cinder legs)* | One `OPERATOR_ONLY=1` pass per extra operator: `nova`, `placement`, `ovn`, `neutron`, `glance`, and `cinder` on the cinder legs |
| 37 | Collect operator coverage (always, `continue-on-error`) | `hack/ci-collect-e2e-coverage.sh tempest`: final flush, one profile per operator, the totals in the job summary |
| 38 | Upload operator coverage | Only when step 37 found a profile. Uploads the profiles to Codecov under `tempest-<op>` and `tempest-common` |
| 39 | `hack/ci-delete-kind-cluster.sh` (always) | Deletes the kind cluster; a cluster that survives is a warning, never a job failure |

The compute-stack steps name their fixtures by suffix glob, because the numeric
prefixes differ between `tests/tempest/nova-<slug>/` and
`tests/tempest/cinder-<slug>/`.

Timeout: 68 minutes, 150 for the `nova` legs and 120 for the `cinder` legs.

### Operator coverage

`e2e-operator`, `e2e-chaos` and `tempest` measure which operator code their
suites reach. The other jobs that deploy operators keep the production image, so
a pull request still exercises the binary that ships.

1. Each of the three jobs sets `E2E_COVERAGE: "true"` in its job-level `env:`,
   and its load steps pass `operator-variant: cover` to `load-e2e-images`. Every
   `<op>-operator:dev` ref the job loads into kind is then the
   `<op>-operator:cover` image `build-e2e-images` built: the manager compiled
   with `-cover -covermode=atomic` and a `-coverpkg` of the operator's module
   and `internal/common`
   ([Operator images](./nix-image-build.md#operator-images)).
2. `hack/ci-deploy-operator.sh` creates `/var/lib/cobaltcore-coverage/<op>` on
   the kind node and gives the operator a hostPath volume of it at `/coverage`,
   with `GOCOVERDIR=/coverage`. The manager writes its counters there every
   minute (`internal/common/bootstrap/coverage.go`). A pod that a chaos pod-kill
   deletes keeps the counters up to its last flush, which an `emptyDir` would
   lose with the pod.
3. "Collect operator coverage" runs `hack/ci-collect-e2e-coverage.sh` with the
   job's family, `e2e`, `chaos` or `tempest`, right before "Delete kind
   cluster". It scales the instrumented managers to 0 so each flushes once
   more, merges the counters into one profile per operator and writes the
   statements and coverage of each operator to the job summary. On a cancelled
   run it skips the scale-down and copies what the last periodic flush wrote.
4. "Upload operator coverage" sends the profiles to Codecov in one upload, under
   the flags `<family>-<op>` and `<family>-common`, with `disable_search: true`
   so the raw counter files stay behind. The flags report and gate no status
   ([Codecov Configuration](#codecov-configuration)).

The collect step runs with `continue-on-error` and the upload with
`fail_ci_if_error: false`, so a coverage problem does not fail a job. The
releases a suite installs with its own `helm install`, those of the `metrics`
and `namespace-scoped-rbac` suites and of `network-policy-egress`, run the
`:cover` binary without a counter volume and are not measured.

### cleanup-e2e-tags

GH-310. Prunes the run-scoped GHCR tags pushed by `build-e2e-images`
(`e2e-${run_id}-*`) so they don't accumulate on the package page. Runs as a
matrix over the E2E target packages after every consumer that might still pull
the images has finished. The `always() && needs.build-e2e-images.result ==
'success'` condition means the cleanup runs on success, failure, cancelled, or
skipped consumer outcomes — but only when `build-e2e-images` actually pushed
something. A job that uses the `load-e2e-images` action and is missing from
`needs` races the deletion, and on a run that skips every listed consumer its
pull fails with `manifest unknown`. `tests/unit/ci/cleanup_e2e_tags_needs.bats`
fails for every such job.

The package list is the `cleanup-e2e-packages` output of the `changes` job,
derived by `hack/ci-generate-cleanup-matrix.sh` from `images/` and `operators/`.
It was a hardcoded list until `keystone-federation-proxy` was left out of it and
accumulated 352 stale tags. A package whose image this run reused carries no
run-scoped tag, so the narrowed plan finds no candidate there and deletes
nothing. If GHCR does not yet know a package, as with a new `images/<name>/`
directory before its first publish from `main`, the cleanup step reports a
warning and the leg exits 0. A full sweep still fails on an unknown package.

Deletion runs through `hack/ghcr-prune-stale-versions.py` in
`--only-tag-pattern` mode, scoped to `^e2e-${run_id}-`. That mode only considers
versions whose tags all match the pattern, excluding untagged versions. The job
runs in parallel with `build-and-push`, which uploads
per-platform manifests untagged via `push-by-digest` and needs those digests
intact for `merge-operator-images` (GH-312).

**Dependencies:** `needs: [changes, build-e2e-images, e2e-operator,
e2e-operator-upgrade, e2e-chaos, e2e-chaos-random, e2e-prometheus,
e2e-controlplane, e2e-controlplane-sso, e2e-autoscaling, e2e-external-keystone,
e2e-multicluster, e2e-orders-multicluster, e2e-ovn-overlay, e2e-nova-libvirt,
keystone-pressure, tempest]`
**Permissions:** `contents: read`, `packages: write`

The job is `continue-on-error`: pruning is housekeeping, and a package whose only
tagged version is the run-scoped one cannot be pruned at all (GHCR refuses to
delete a package's last version). The nightly `cleanup-e2e-stale-tags` job in
`cleanup-images.yaml` is the safety net for anything a cancelled run leaks. It
keeps a version that a run still in progress tagged, since a reproducible build
can add a new run's tag to a version older than 24 hours
([Retention](build-images-workflow.md#retention)).

Timeout: 15 minutes.

### build-and-push

Builds operator container images per platform on native runners and pushes each
single-arch image by digest. Runs only on push events (main branch or
v* tags) — skipped on pull requests. The multi-arch manifest list and final tags are
assembled by the subsequent `merge-operator-images` job.

Publish-only-on-merge: the merged commit's PR was already green, so the E2E suite is
not re-run on push. The job depends only on `changes` (for the operator matrix) and
builds the image from the flake, independent of `build-e2e-images`.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'push' && needs.changes.outputs.has-e2e-operators == 'true'`
**Permissions:** `contents: read`, `packages: write`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `platform-pair` composite action | Converts `linux/amd64` → `linux-amd64` for artifact names |
| 3 | `registry-login` composite action | Authenticates to GHCR (`github.actor` / `GITHUB_TOKEN`); skopeo in step 5 reads the credentials `docker login` wrote |
| 4 | `setup-nix` composite action | Installs Nix and reads the `cobaltcore` Cachix cache, pushing to it with `CACHIX_AUTH_TOKEN` on a push to `main` and never on a `v*` tag push |
| 5 | `build-nix-image` composite action | Builds the flake attribute `<operator>-operator-image`, scans its store paths with vulnix (report artifact `vulnix-operator-<operator>-<platform-pair>`), pushes the stream by digest with skopeo as an OCI manifest (`manifest-format: oci`), so the index of `merge-operator-images` can carry an annotation, and exports the digest as the artifact `digests-operator-<operator>-<platform-pair>`, retention: 1 day |

**Matrix strategy:**

```yaml
strategy:
  fail-fast: false
  matrix:
    operator: ${{ fromJson(needs.changes.outputs.e2e-operators).operator }}
    platform:
      - name: linux/amd64
        runner: ubuntu-latest
      - name: linux/arm64
        runner: ubuntu-24.04-arm
```

The image is `nix/lib/operator-image.nix` for the operator
([Operator images](./nix-image-build.md#operator-images)). The Cachix cache of step 4
takes the place of a layer cache: a build whose inputs the cache holds compiles nothing and
spends its time in the vulnix scan. Timeout: 30 minutes.

### merge-operator-images

Downloads per-platform digests from `build-and-push`, assembles the multi-arch manifest
list, pushes it with the final tags, and signs its digest with cosign
([Cosign Signing](#cosign-signing)).

**Dependencies:** `needs: [changes, build-and-push]`
**Condition:** `if: github.event_name == 'push' && needs.build-and-push.result == 'success'`
**Permissions:** `contents: read`, `packages: write`, `id-token: write`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `Setup Docker registry` | The `setup-docker-registry` composite action: sets up Buildx, authenticates to GHCR with the `registry-login` composite action, and installs cosign |
| 3 | `Read the chart version` | Step id `chart`. Reads the version of `operators/<op>/helm/<op>-operator/Chart.yaml` with `hack/ci-read-chart-version.sh` and writes it as `version`; a value that is not `X.Y.Z` writes nothing and logs a `::warning::`, so the index gets no chart-version tag but keeps `sha-<full-sha>` and `latest` |
| 4 | `docker/metadata-action@v6` | Generates final image tags and, with `DOCKER_METADATA_ANNOTATIONS_LEVELS: index`, the index annotations (`created`, `revision`, `source`, `url`, `version`, and title, description, licenses and vendor as the image labels set them) |
| 5 | Download digests | `actions/download-artifact@v8` | Downloads all `digests-operator-<operator>-*` artifacts |
| 6 | `Create and push manifest list` | `docker buildx imagetools create` with the annotations from step 4 and `--annotation "index:org.opencontainers.image.revision=${GITHUB_SHA}"` assembles per-platform digests under the final tags from step 4; `hack/ci-resolve-e2e-images.sh` reads the revision annotation. Step id `manifest`: `--metadata-file "${RUNNER_TEMP}/imagetools-metadata.json"` reports the digest of the pushed index, and the step writes it as `digest`. A metadata file without a `sha256:` digest fails the step |
| 7 | `Sign the manifest list` | Runs `hack/ci-cosign-sign.sh` on `ghcr.io/c5c3/<operator>-operator@<digest>` with the `digest` of step 6 |

**Matrix strategy:** Same `operator` dimension as `build-and-push` (via `fromJson(needs.changes.outputs.e2e-operators)`).

**Image tagging strategy:**

| Trigger | Tags Applied |
| --- | --- |
| Push to main | `sha-<full-sha>`, `latest`, `<chart version>` (the operator's `Chart.yaml` version, e.g. `0.14.0`) |
| Push v* tag (from main) | `sha-<full-sha>`, `latest`, `<version>` (e.g. `0.1.0`, v prefix stripped) |
| Push v* tag (from non-main) | `sha-<full-sha>`, `<version>` (no `latest` — restricted to default branch) |

Images are published at `ghcr.io/c5c3/<operator>-operator:<tag>`. The chart-version
tag carries the `enable={{is_default_branch}}` rule of `latest`, so on `main` the two
name one digest. `hack/ghcr-prune-stale-versions.py` keeps a version with a bare
`X.Y.Z` tag forever, and once `Chart.yaml` moves past a version no push writes that
tag again. The operator upgrade suites pin their baseline to it
([Operator Upgrade E2E Tests](../testing/operator-upgrade-e2e-tests.md)).

### helm-push

Packages and pushes operator Helm charts to the GHCR OCI registry and signs each
chart's digest with cosign ([Cosign Signing](#cosign-signing)).
Runs only on push events — skipped on pull requests. Like `build-and-push`, this is
publish-only-on-merge: the chart is packaged and pushed for every changed operator on
push without re-running the E2E suite.

**Dependencies:** `needs: [changes]`
**Condition:** `if: github.event_name == 'push' && needs.changes.outputs.has-e2e-operators == 'true'`
**Permissions:** `contents: read`, `packages: write`, `id-token: write`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `azure/setup-helm@v5` | Installs Helm CLI `HELM_VERSION` |
| 3 | `Setup Docker registry` | The `setup-docker-registry` composite action with `setup-buildx: 'false'`: runs the `docker login` whose configuration `helm push` and cosign read, and installs cosign. The job builds no image and starts no Buildx builder |
| 4 | Package and push | Step id `push`. Packages chart and pushes it to `oci://ghcr.io/c5c3/charts/` with `hack/ci-helm-push.sh`, which writes the outputs `digest` and `ref` |
| 5 | `Sign the chart` | Runs `hack/ci-cosign-sign.sh` on the `ref` of step 4 |

**Chart version derivation:**

| Trigger | Version |
| --- | --- |
| Push to main | Default version from `Chart.yaml` |
| Push v* tag | SemVer derived from tag (v prefix stripped, e.g. `v0.1.0` → `0.1.0`) |

**Matrix strategy:** Same `operator` dimension as `build-and-push` (via
`fromJson(needs.changes.outputs.e2e-operators)`), so every changed operator's chart is
packaged and pushed.

The `make helm-package` target packages `operators/<operator>/helm/<operator>-operator/`.
When `CHART_VERSION` is set (for tag pushes), it overrides the version in `Chart.yaml`.

**Push retry:** `helm push` uploads the chart manifest by digest, fetches that
digest back and uploads it again under the chart version. ghcr.io now and then
answers the fetch with 404, and helm fails with `Error: failed to perform "Tag"
on destination: sha256:<digest>: not found`. The manifest is in the registry by
then, but the chart version still points at the previous push. Runs 39266486878
(`helm-push (horizon)`) and 39922685226 (`helm-push (placement)`) failed this
way. `hack/ci-helm-push.sh` retries this one error, up to three attempts in
total with a 5 s and a 15 s pause, the backoff `hack/ci-merge-manifest.sh` uses
for the same ghcr.io behaviour. Helm stamps the archive's modification time as
the manifest's creation time, so the retry builds the same manifest, skips what
the registry already serves and repeats the tag step. Every other error fails on
the first attempt. `tests/unit/hack/ci_helm_push.bats` covers the script, and
`tests/unit/ci/helm_wiring.bats` fails when a workflow runs `helm push`
directly.

**Pushed digest:** helm ends a successful push with `Pushed: <repository>:<version>`
and `Digest: sha256:<digest>`. `hack/ci-helm-push.sh` reads the last of each from
the attempt that succeeded and, when `GITHUB_OUTPUT` is set, writes `digest`
(`sha256:<digest>`) and `ref` (`<repository>@sha256:<digest>`). A push that
succeeds without either line exits 1, because the sign step would have no
digest to sign.

### helm-push-target-cluster

Packages the `target-cluster-access` chart and pushes it to the GHCR OCI
registry. Runs only on push events and is skipped on pull requests. Like
`helm-push`, this is publish-only-on-merge. It is a job of its own because
`helm-push` is a per-operator matrix: a step inside that matrix would package
and push this single chart once per matrix entry, and the entries would race on
the same registry tag.

**Dependencies:** `needs: [changes]`
**Condition:** Runs on `push` events when the `target-cluster-chart` output of
`changes` is `true`.
**Permissions:** `contents: read`, `packages: write`, `id-token: write`

`hack/ci-resolve-changes.sh` sets `target-cluster-chart` when the
`target_cluster_chart` class changed, and forces it on for a `v*` tag push. The
class has three paths: `deploy/bases/target-cluster-access/**`, and
`hack/ci-helm-push.sh` and `hack/ci-cosign-sign.sh`, which push and sign the
chart, so a change to either script publishes and signs it again.
`.github/workflows/ci.yaml` is not in the class. It changes in most pull
requests, and each match would push the same chart version again under a new
digest.

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `azure/setup-helm@v5` | Installs Helm CLI `HELM_VERSION` |
| 3 | `Setup Docker registry` | As in `helm-push`: the `docker login` `helm push` and cosign read, and cosign, without a Buildx builder |
| 4 | `Package and push Helm chart` | Step id `push`. Removes stale `target-cluster-access-*.tgz` files, runs `make helm-package-target-cluster` and pushes the tarball to `oci://ghcr.io/c5c3/charts` with `hack/ci-helm-push.sh` (see [push retry](#helm-push)), which writes the outputs `digest` and `ref` |
| 5 | `Sign the chart` | Runs `hack/ci-cosign-sign.sh` on the `ref` of step 4 |

**Chart version derivation:**

| Trigger | Version |
| --- | --- |
| Push to main | Default version from `Chart.yaml` |
| Push v* tag | The tag name without its `v` prefix, passed as `CHART_VERSION="${GITHUB_REF_NAME#v}"` |

The `make helm-package-target-cluster` target packages
`deploy/bases/target-cluster-access/`. When `CHART_VERSION` is set, the
target passes it to `helm package` as `--version`, which overrides the version in
`Chart.yaml`. The target runs no `helm dependency build`, because the chart has
no subchart.

No other job lists `helm-push-target-cluster` in `needs`. `github-release` waits
for `helm-push` only, and its `files: "*-operator-*.tgz"` pattern does not match
this chart's tarball.

Runs on `ubuntu-latest`. Timeout: 15 minutes.

### github-release

Creates a GitHub Release with auto-generated release notes on v* tag pushes.

**Dependencies:** `needs: [changes, merge-operator-images, helm-push]`
**Condition:** `if: startsWith(github.ref, 'refs/tags/v') && needs.merge-operator-images.result == 'success' && needs.helm-push.result == 'success'`
**Permissions:** `contents: write`

| Step | Action | Details |
| --- | --- | --- |
| 1 | `actions/checkout@v7` | Checks out the repository (SHA-pinned) |
| 2 | `azure/setup-helm@v5` | Installs Helm CLI `HELM_VERSION` for chart packaging |
| 3 | Package Helm charts | Packages operator Helm charts with release version |
| 4 | `softprops/action-gh-release@v3` | Creates release with `generate_release_notes: true` and attaches chart tarballs |

This job runs only after both `merge-operator-images` and `helm-push` complete
successfully, ensuring the final multi-arch manifest list and charts are published before
the release is created. Helm chart tarballs
are attached as release assets for direct download. Timeout: 8 minutes.

## Cosign Signing

`merge-operator-images`, `helm-push` and `helm-push-target-cluster` sign what they
push with cosign, keylessly through Sigstore OIDC. A signature names a digest: the
index digest of each of the ten operator images, and the manifest digest of each of
the ten operator charts and of `target-cluster-access`. The three jobs run on a push
to `main` and on a `v*` tag push, and both sign. A pull request signs nothing. An
image or chart digest pushed before the publish jobs signed has no signature, among
them the baseline versions the operator upgrade suites pin.

### Signing script

Each job passes the digest its own push reported to `hack/ci-cosign-sign.sh`, as
`<repository>@sha256:<digest>`. `merge-operator-images` reads it from the metadata
file of `docker buildx imagetools create`, and the chart jobs from the `Digest:`
line of `helm push`. The script runs `cosign sign --yes` and then `cosign verify`
against the identity below, the command a consumer runs, with cosign's stdout
discarded. Each command gets three attempts, with a 5 s and a 15 s pause
(`COSIGN_ATTEMPTS` and `COSIGN_DELAY` change them). Every failure is retried: a
second signature of one digest adds a second bundle, and `cosign verify` accepts
either. A sign that still fails runs no verify.

When either command fails on its last attempt, the job fails. The artifact is in
the registry under its tags by then, unsigned, and a consumer that verifies rejects
it. Re-running the failed job pushes again and signs what it pushed.

### Identity

cosign exchanges the job's GitHub OIDC token for a Fulcio certificate whose subject
is `https://github.com/` followed by the run's `GITHUB_WORKFLOW_REF`:

| Field | Value |
| --- | --- |
| Issuer | `https://token.actions.githubusercontent.com` |
| Subject, push to `main` | `https://github.com/C5C3/cobaltcore/.github/workflows/ci.yaml@refs/heads/main` |
| Subject, `v*` tag push | `https://github.com/C5C3/cobaltcore/.github/workflows/ci.yaml@refs/tags/<tag>` |

The subject names the workflow file, so it changes if the publish jobs move to
another workflow. The images of the image workflow carry the subject of
`build-images.yaml` instead
([Verifying Signatures](build-images-workflow.md#verifying-signatures)). Each
signature also adds an entry to the public Rekor transparency log that names the
repository, the workflow and the digest.

### Where the signature is stored

cosign writes a Sigstore bundle as an OCI referrer of the signed digest. ghcr.io
serves no referrers API, so cosign stores the bundle under a `sha256-<digest>` tag in
the same package. `hack/ghcr-prune-stale-versions.py` keeps such a version for as
long as it keeps the digest the tag names, so the nightly cleanup does not delete
the signature of an operator image it keeps. No cleanup job covers the chart
packages. `helm pull` without `--version` and a Flux `HelmRepository` of type `oci`
choose among the tags that parse as semantic versions, and `sha256-<digest>` is not
one.

### Verifying a signature

```bash
digest="$(crane digest ghcr.io/c5c3/keystone-operator:latest)"
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/C5C3/cobaltcore/.github/workflows/ci.yaml@refs/heads/main \
  "ghcr.io/c5c3/keystone-operator@${digest}"

digest="$(crane digest ghcr.io/c5c3/charts/keystone-operator:<version>)"
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/C5C3/cobaltcore/.github/workflows/ci.yaml@refs/heads/main \
  "ghcr.io/c5c3/charts/keystone-operator@${digest}"
```

Each command verifies the digest the tag names when `crane digest` reads it. The
publish jobs move `latest` and push a chart version again under a new digest, so
a tag can name another digest by the time it is pulled; a deployment that names
`@${digest}` runs the artifact that was verified.

For an artifact a `v*` tag push published, the identity ends in `@refs/tags/<tag>`
in place of `@refs/heads/main`.

A Flux `OCIRepository` verifies the chart signature with `spec.verify`. `layerSelector`
hands the chart tarball to a `HelmRelease` `chartRef` unaltered, as in
`deploy/bases/operators/sources/openbao-operator.yaml`:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: keystone-operator
  namespace: flux-system
spec:
  interval: 1h
  url: oci://ghcr.io/c5c3/charts/keystone-operator
  layerSelector:
    mediaType: application/vnd.cncf.helm.chart.content.v1.tar+gzip
    operation: copy
  ref:
    semver: ">=0.16.0 <1.0.0"
  verify:
    provider: cosign
    matchOIDCIdentity:
      - issuer: ^https://token\.actions\.githubusercontent\.com$
        subject: ^https://github\.com/C5C3/cobaltcore/\.github/workflows/ci\.yaml@refs/heads/main$
```

Flux verifies this signature format from version 2.8 (source-controller v1.8.0).
No job of this repository runs Flux against these signatures; CI proves them with
`cosign verify` alone, in the job that signs. The lower bound of `ref.semver` is
0.16.0, the version `operators/keystone/helm/keystone-operator/Chart.yaml` named when
the publish jobs began to sign, so the source selects no version pushed without a
signature.

### Test coverage

| Test | Covers |
| --- | --- |
| `tests/unit/hack/ci_cosign_sign.bats` | `hack/ci-cosign-sign.sh` under a stubbed `cosign`: the sign and verify arguments for a branch and a tag, the retries and their limit, the verify that never runs after a failed sign, and the usage and environment errors |
| `tests/unit/hack/ci_helm_push.bats` | The `digest` and `ref` outputs of `hack/ci-helm-push.sh`, and the exit 1 when helm prints no `Pushed` or `Digest` line |
| `tests/unit/ci/operator_image_jobs.bats` | The `--metadata-file` of the manifest step and the `digest` it writes, and the failure without one |
| `tests/unit/ci/publish_signing.bats` | `id-token: write` on the three jobs alone and not in the workflow-level permissions, their `Setup Docker registry` and sign steps in order, `setup-buildx: 'false'` in the two chart jobs, no `cosign` command in `ci.yaml`, the push-only condition, and the `target_cluster_chart` paths |

## Kolla-Ansible spike workflow

`.github/workflows/spike-kolla-keystone.yaml`, named `Spike: Kolla-Ansible
Keystone`, runs the spike of #1944. It deploys a Kolla-Ansible Keystone of release
2026.1 next to a kind cluster on a `self-hosted` runner and measures what #1943
needs for its migration test. The workflow is not part of `ci.yaml`. The e2e job
of #1951 replaces it.

The target is `kolla-spike-host`, a privileged container with systemd as PID 1
and a Docker daemon of its own, at 198.18.0.10 on the Docker network `kolla-spike`
(198.18.0.0/24), which the kind node joins. The VIP is 198.18.0.250, in the half
of the subnet Docker never hands out. The container's `/var/lib/docker` is the
volume `kolla-spike-docker`, so Kolla's images and volumes live on it and go with
it. The deploy script makes every mount in the container shared, since
`kolla_toolbox` binds `/run` with shared propagation and systemd does not make
`/` shared inside a container. Nothing of the deployment touches the runner's
packages, sysctls, network links or `/etc`, and no step needs sudo.

`globals.yml` enables Keystone, turns off RabbitMQ and Fluentd, and sets
`prechecks_enable_host_ntp_checks: "no"`, since the container runs no time
daemon.

### Pinned inputs

Every input of a deployment is pinned but Kolla's images:

| Input | Pin |
| --- | --- |
| Kolla-Ansible | the commit `KOLLA_ANSIBLE_REF` of `hack/ci-kolla-deploy.sh` |
| Base image of `kolla-spike-host` | `BASE_IMAGE` of `hack/ci-kolla-deploy.sh`, `ubuntu:24.04` at a digest |
| Ubuntu packages of `kolla-spike-host`, Docker among them | `APT_SNAPSHOT` of `hack/ci-kolla-deploy.sh`, a snapshot of the archive on `snapshot.ubuntu.com`, passed to `apt-get --snapshot`. It must not be older than the base image's packages, whose exact dependencies an older snapshot cannot satisfy. The base image has no CA bundle, so a throwaway build stage takes one from the current archive to reach the snapshot over HTTPS, and the snapshot's `ca-certificates` replaces it |
| Python packages of the venv | `hack/ci-kolla-constraints.txt`, one `name==version` per package, passed to `pip install --constraint` |
| Ansible collections | `hack/ci-kolla-collections.yml`, one version per collection and a commit for `openstack.kolla`, installed with `ansible-galaxy collection install` in place of `kolla-ansible install-deps`, whose version ranges float |
| Kolla's images | none: `quay.io/openstack.kolla` rebuilds its `2026.1` tags daily and serves no manifest a tag moved away from, and Kolla-Ansible cannot pull by digest. `images.tsv` records the digest of each image a run pulled |

The pin files carry no Renovate rule: the e2e job of #1951 owns the pins once it
replaces the spike, and mirroring the images is its decision too.

### Triggers and concurrency

| Event | Runs |
| --- | --- |
| `pull_request` that changes the workflow or a `hack/ci-kolla-*` file | `spike` |
| `workflow_dispatch` | `spike` |

The path filter `hack/ci-kolla-*` covers the four scripts, the file they source
(`hack/ci-kolla-common.sh`) and both pin files. A fork's pull request does not run
the job: its `if:` states the fork clause (see
`tests/unit/ci/self_hosted_fork_guard.bats`), which a dispatch, with no pull
request, always passes.

The concurrency group is `spike-kolla-keystone-<ref>` with
`cancel-in-progress: false`, so a newer push waits for the run in flight: a
deployment cut off halfway leaves no record, and the next job's sweep would have to
clear it. GitHub keeps one pending run per group, so at most one run waits.

### Job

The job `spike` runs on `self-hosted` with a 90-minute wall and the top-level
permission `contents: read` alone. It sets `KOLLA_OUT` to `_output/kolla-spike`.

| # | Step | Runs | Condition |
| --- | --- | --- | --- |
| 1 | checkout | `actions/checkout`, `persist-credentials: false` | |
| 2 | Sweep Kolla leftovers | `hack/ci-kolla-sweep.sh` | |
| 3 | Audit the baseline | `hack/ci-kolla-sweep.sh --audit` | |
| 4 | Create kind cluster | the [`create-kind-cluster`](#composite-action-create-kind-cluster) action with `hack/kind-config.yaml` | |
| 5 | Secure disk space | `hack/ci-ensure-disk-space.sh` with `DISK_SPACE_REQUIRED_GIB: "20"` | |
| 6 | Set up Buildx for K-ORC provenance | `docker/setup-buildx-action`, driver `docker` | |
| 7 | Deploy K-ORC | `hack/ci-deploy-korc.sh` | |
| 8 | Interrupt a deployment | `hack/ci-kolla-deploy.sh` with `KOLLA_INTERRUPT_AT_CONTAINER: mariadb` | |
| 9 | Sweep the interrupted deployment | `hack/ci-kolla-sweep.sh` | |
| 10 | Audit after the interruption | `hack/ci-kolla-sweep.sh --audit` into `audit-interrupted.txt` | `!cancelled()` and step 9 not skipped |
| 11 | Deploy Kolla-Ansible | `hack/ci-kolla-deploy.sh` | |
| 12 | Probe reachability | `hack/ci-kolla-probe.sh reach` | |
| 13 | Probe RabbitMQ | `hack/ci-kolla-probe.sh rabbitmq` | `!cancelled()` |
| 14 | Probe K-ORC | `hack/ci-kolla-probe.sh korc` | `!cancelled()` |
| 15 | Sweep | `hack/ci-kolla-sweep.sh` | `always()` |
| 16 | Audit the runner | `hack/ci-kolla-sweep.sh --audit` into `audit-final.txt` | `always()` |
| 17 | Write the record | `hack/ci-kolla-record.sh`, then `record.md` into the step summary | `always()` |
| 18 | Upload the record | `actions/upload-artifact`, artifact `kolla-spike`, 14 days | `always()` |
| 19 | Delete kind cluster | `hack/ci-delete-kind-cluster.sh` | `always()` |

The interruption in step 8 ends the deployment the way a cancelled job does, so
every run tests the sweep against a half-deployed runner. The 20 GiB of step 5 is
provisional: the ten Kolla images are about 2.2 GB compressed, and the record's
disk figures set the value for #1951. `tests/unit/ci/kolla_spike_workflow.bats`
checks the triggers, the concurrency group, the `if:` expression and the steps.

### Scripts

All four scripts source `hack/ci-kolla-common.sh`, which holds the names of the
spike's Docker objects, the label `cobaltcore.kolla-spike=true` every one of them
carries, the defaults of `KOLLA_WORK` and `KIND_CLUSTER`, and the prefix
`KOLLA_HOST_ROOT` the tests put in front of every host path. The scripts write into
`KOLLA_OUT`. They exit 0 when done, 1 on a failure and 2 on a usage error, and
each failure prints an `::error::` annotation; the record script never exits 1.
Their tests live under `tests/unit/hack/ci_kolla_*.bats` and fake Docker and
kubectl; in the tests of the deploy and the sweep, a call to sudo, `ip`, `sysctl`
or `apt-get` fails the test.

#### hack/ci-kolla-deploy.sh

`hack/ci-kolla-deploy.sh` takes no argument. It builds and starts the target,
installs Kolla-Ansible and its collections into a venv inside it from the pins
above, and runs `kolla-ansible prechecks --use-test-images`, `pull`, `deploy` and
`post-deploy` with the venv's `bin` first on `PATH`. It never runs
`bootstrap-servers`, which would reconfigure Docker and edit `/etc/hosts`.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_OUT` | `_output/kolla-spike` | Measurement directory |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/kolla-spike` | Working directory (mode 700), never uploaded. Holds `target.env` (mode 600) with the API address, the VIP and the admin password for the probes |
| `KOLLA_INTERRUPT_AT_CONTAINER` | (empty) | Runs the sequence after the target in a process group of its own and kills the group with `KILL` once the target's Docker holds a container of this name. Writes `interrupt.txt` alone and exits 0. When preparing the target fails or the sequence ends first, `interrupt.txt` says so and the script exits 1 |
| `KIND_CLUSTER` | `cobaltcore` | kind cluster whose node joins `kolla-spike` |

Exit 0 means deployed, or interrupted as asked. A failed phase records `failed` in
`timings.tsv` and exits 1. The admin password is masked in the log, never on a
command line and never in `KOLLA_OUT`.

#### hack/ci-kolla-sweep.sh

`hack/ci-kolla-sweep.sh [--audit]` removes what the spike left on the runner and
reads no state from the job that left it. It runs in this order and skips a step
with nothing to remove:

1. Containers attached to a network labelled `cobaltcore.kolla-spike=true`
   without the label (the kind node) are disconnected, then the labelled
   containers, volumes and networks are removed, then the image
   `cobaltcore/kolla-spike-host:local`. Kolla's containers, volumes and images
   live in the target's Docker, on the labelled volume, and go with it.
2. `/tmp/kolla-spike` and `KOLLA_WORK`.

Docker is the runner user's own daemon, so the sweep needs no sudo. It does not
call `kolla-ansible destroy`: removing the target takes everything Kolla-Ansible
made with it. With `--audit` it changes nothing and prints
`residue: <kind> <name>` per leftover, then `audit: no residue` or
`audit: <n> residue`, and exits 1 on a residue.

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/kolla-spike` | Working directory of the deploy script, removed in step 2 |
| `KOLLA_OUT` | (empty) | When set, appends `sweep` to `timings.tsv` and `after-sweep` to `disk.tsv` |
| `KOLLA_AUDIT_FILE` | (empty) | File the audit also writes its output to |

Exit 1 also covers a `docker` that cannot list what is there, since an empty list
would read as a runner with nothing left. Exit 2 covers a missing `docker`.

#### hack/ci-kolla-probe.sh

`hack/ci-kolla-probe.sh <reach|rabbitmq|korc>` reads `KOLLA_WORK/target.env` as
data. Each check runs one embedded Python program in the pod `kolla-probe` or in
`kolla_toolbox`, which takes the admin password from its environment. The pods,
the Secrets and the NodePort Service `kolla-http` live in the namespace
`kolla-spike`.

| Probe | Checks | Fails on |
| --- | --- | --- |
| `reach` | From the pod: Keystone's `/v3` on the VIP, a password login of `admin`, the server greeting of ProxySQL on the VIP and of MariaDB on the API address, and Memcached's `version`. From `kolla_toolbox`: the NodePort Service at the kind node's address on `kolla-spike`, and its ClusterIP | any row but the ClusterIP row, which shows whether a route would be needed |
| `rabbitmq` | The `rabbitmq` container, the notification driver of the rendered `keystone.conf`, Keystone's health, AMQP errors in its logs, and a token issue | `rabbitmq_left_out=no` |
| `korc` | Per case, a seeded service and endpoint: `managed-delete` expects the row gone after the CR's delete, `managed-detach` and `import-then-promote` expect it kept. Every Endpoint CR names the import of the Region `RegionOne`; when that import is not `Available`, no Endpoint CR is applied and the Endpoint rows read `no-region` at once | a row that differs from K-ORC's source, a CR not `Available` in time, or a Region import that is not `Available` |

| Variable | Default | Description |
| --- | --- | --- |
| `KOLLA_OUT` | `_output/kolla-spike` | Measurement directory |
| `KOLLA_WORK` | `${RUNNER_TEMP:-/tmp}/kolla-spike` | Directory that holds `target.env` |
| `KIND_CLUSTER` | `cobaltcore` | kind cluster |
| `KORC_SOURCE` | `deploy/bases/operators/sources/k-orc.yaml` | Flux source that names the K-ORC commit recorded in `korc.tsv` |
| `WAIT_TIMEOUT` | `180s` | Wait for a pod or a K-ORC CR |

#### hack/ci-kolla-record.sh

`hack/ci-kolla-record.sh` takes no argument and writes `KOLLA_OUT/record.md` from
the files below, with the headings Environment, Answers, Timings, Disk, Images and
volumes, Memory, Reachability, RabbitMQ, K-ORC and Residue. Answers holds one line
per question of the spike with its verdict and the files behind it. A missing
file renders as `not measured`, and the script exits 0 with whatever it finds, so
a red run still uploads a record. Its one variable is `KOLLA_OUT`, with the same
default as above.

| File | Written by | Content |
| --- | --- | --- |
| `env.txt` | deploy | `key=value` facts: runner, OS, kernel, `/dev/kvm`, CPU virtualisation flags, Kolla-Ansible commit, base image, archive snapshot, Docker and Python versions of the target; a fact whose command fails reads `unknown` |
| `timings.tsv` | deploy, sweep | `<phase><TAB><seconds>`, or `failed`, per phase, and a `sweep` row per sweep |
| `disk.tsv` | deploy, sweep | `<point><TAB><used KiB><TAB><free KiB>` at `start`, `after-pull`, `after-deploy` and `after-sweep` |
| `images.tsv`, `volumes.tsv` | deploy | Kolla's images with digest and size, and its volumes with size |
| `memory.tsv`, `containers.txt` | deploy | `docker stats` per Kolla container, and their names |
| `interrupt.txt` | deploy, interrupt mode | `interrupted at <name> after <seconds>s`, `prepare-target failed (exit <n>) before <name>` or `sequence ended (exit <n>) before <name> after <seconds>s` |
| `audit-interrupted.txt`, `audit-final.txt` | sweep `--audit` | the audit after the interruption and at the end |
| `reach.tsv` | probe `reach` | `<direction><TAB><target><TAB><address><TAB><ok or fail><TAB><detail>` |
| `rabbitmq.txt` | probe `rabbitmq` | `key=value` lines ending in `rabbitmq_left_out=<yes or no>` |
| `korc.tsv` | probe `korc` | the K-ORC commit, then `<kind><TAB><case><TAB><adopted><TAB><row after delete><TAB><expected><TAB><match or differ>` |

The record counts the last row of each name in `timings.tsv` and `disk.tsv`,
since a job sweeps three times. A K-ORC row of `timeout`, `unknown` or
`no-region` makes the K-ORC answer `unclear`.

### What stays on a runner

The sweep leaves two things behind:

- The BuildKit cache of the target's image build, which holds the base image's
  layers. The runner's own disk guard clears it once the Docker disk is 80% full
  after a job (see `hack/ci-ensure-disk-space.sh`).
- A loaded `ip_vs` module. Kolla-Ansible's `modprobe ip_vs` in the privileged
  target loads it into the runner's kernel, and nothing records whether it was
  loaded before, so the sweep does not unload it. The audit prints it as a
  `note:` line, which does not fail it.

### The record and the issue comment

The job writes `record.md` into its step summary and uploads `KOLLA_OUT` as the
artifact `kolla-spike` for 14 days, after a red step too. The workflow holds no
write token: a maintainer writes the comment on #1944 from the record.

## Reusable CI Scripts

Repeated inline shell logic from E2E jobs is extracted into standalone scripts under
`hack/`. Each script uses `set -euo pipefail`, includes an SPDX Apache-2.0 header, and
passes shellcheck. All scripts are designed to work both in CI and locally
against any kubeconfig.

### hack/ci-dump-diagnostics.sh

Dumps diagnostic information after E2E failures. Shared across every `e2e-*` job and the
`tempest` job.

| Environment Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `OPERATOR` | No | (empty) | When set, emits operator-specific diagnostics (pod logs, CR status, job logs) |
| `OPERATOR_ONLY` | No | (empty) | When set, emits only the three sections that differ per operator (operator pods, operator logs, CR status). For callers that loop over several operators in one job, where the infrastructure block and the `NAMESPACE` Job and pod logs are the same dump every pass |
| `NAMESPACE` | No | `openstack` | Kubernetes namespace for operator-specific queries |

**Infrastructure diagnostics (always emitted):** HelmReleases, pods, DaemonSets, the OpenBao
server log (`openbao-0` in `shared-services`, last 200 lines, a `SKIP:` line with kubectl's
reason on a cluster without it), the K-ORC controller log (`deploy/orc-controller-manager`
in `orc-system`, a `SKIP:` line with kubectl's reason on a cluster without it), events
(last 50), and Flux logs across all namespaces.

**Operator diagnostics (when `OPERATOR` is set):** Operator pods and logs, job descriptions
and logs in the target namespace, all pod logs (current and previous) in the namespace,
operator CR status conditions, and ConfigMaps.

Usage:

```bash
hack/ci-dump-diagnostics.sh                    # infra-only diagnostics
OPERATOR=keystone hack/ci-dump-diagnostics.sh   # + operator-specific diagnostics
OPERATOR=nova OPERATOR_ONLY=1 hack/ci-dump-diagnostics.sh  # the operator sections alone
```

### hack/ci-deploy-operator.sh

Deploys an operator into a kind cluster by installing CRDs, waiting for establishment, and
deploying the operator via Helm with the specified container image.

| Environment Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `OPERATOR` | Yes | - | Operator name (e.g. `keystone`) |
| `IMAGE_REPO` | Yes | - | Full image repository (e.g. `ghcr.io/c5c3/keystone-operator`) |
| `IMAGE_TAG` | No | `dev` | Image tag |
| `DEFAULT_IMAGE_PULL_POLICY` | No | `IfNotPresent` | The operator's default image pull policy (`Always`, `IfNotPresent` or `Never`), passed as `--set controller.defaultImagePullPolicy=<value>`. Any other value exits 1 with an `::error::` line before anything is applied. |
| `E2E_COVERAGE` | No | `false` | `true` gives the operator a coverage counter volume and `GOCOVERDIR` (below). Empty means `false`; any other value exits 1 with an `::error::` line before anything is applied. |
| `KIND_CLUSTER` | No | `cobaltcore` | The kind cluster whose nodes get the counter directory |
| `HELM_UPGRADE` | No | `false` | `true` runs `helm upgrade` on the existing `<op>-operator` release instead of `helm install`, with the same CRD apply and `--set` list and without `--create-namespace`. Every operator upgrade suite except keystone's uses it. Any other value than `true` or `false` exits 1 with an `::error::` line before anything is applied. |

The script runs `kubectl apply --server-side --force-conflicts -f <chart>/crds/`, waits for
CRD establishment, then runs `helm install` (`helm upgrade` under `HELM_UPGRADE=true`)
with `image.pullPolicy=Never` (suitable for kind-loaded images) and `controller.defaultImagePullPolicy=IfNotPresent`, so the
workloads run the service images CI loaded into kind under the published tag.
The script passes `controller.defaultImagePullPolicy` only when the chart's
`values.schema.json` names it: a released chart installed through `CHART_DIR`
that predates the value rejects the unknown key, and its operator sets no pull
policy anyway. The banner line `Image pull policy` shows the value, or
`<chart has no such value>`. Server-side apply keeps the CRD out of the 262,144-byte
`last-applied-configuration` annotation that client-side apply writes, which the Nova and
Cinder CRDs exceed.

Under `E2E_COVERAGE=true`, which the `e2e-operator`, `e2e-chaos` and `tempest` jobs
set ([Operator coverage](#operator-coverage)), the script checks before it applies the
CRDs that the chart's `values.schema.json` names `extraVolumes` (operator-library 0.12.0
or later), lists the nodes with `kind get nodes --name "${KIND_CLUSTER}"` and creates
`/var/lib/cobaltcore-coverage/<op>` with mode 1777 on each through `docker exec`. The
manager runs as uid 65532, and a hostPath directory the kubelet creates belongs to
root. A chart without the value, a cluster without nodes and a failing `docker exec`
each exit 1 with an `::error::` line. `helm install` then gets three `--set-json`
values: an `extraVolumes` entry `coverage`, a hostPath of that directory with
`type: Directory`, so a missing directory fails the pod at start; an
`extraVolumeMounts` entry at `/coverage`; and `extraEnv` with `GOCOVERDIR=/coverage`.
The banner line `E2E coverage` shows the value.
`tests/unit/hack/ci_deploy_operator_coverage.bats` covers it with stub `helm`,
`kubectl`, `kind` and `docker` binaries.

Usage:

```bash
OPERATOR=keystone IMAGE_REPO=ghcr.io/c5c3/keystone-operator hack/ci-deploy-operator.sh
```

### hack/ci-nix-build-e2e-images.sh

Builds the Nix images of an e2e run inside the `nixos/nix` container step `Build Nix
images` of `build-e2e-images`, with the workspace as its working directory. It reads the
image set `hack/ci-resolve-e2e-images.sh` wrote.

| Environment Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `BUILD_SERVICE_IMAGES` | No | (empty) | One `<service> <release> [<image>]` line per image; a line without a third field builds the service's own image, a line with one (`nova-compute`) the attribute of that derived image |
| `BUILD_TEMPEST_RELEASES` | No | (empty) | The releases whose Tempest image is built |
| `BUILD_OVN` | No | (empty) | `true` builds the ovn image, the flake attribute `ovn-image` |
| `OVN_VERSION` | With `BUILD_OVN` | (empty) | The pinned OVN version, the tag `docker load` prints for the ovn image; `hack/ci-resolve-e2e-images.sh` writes it |
| `BUILD_LIBVIRT` | No | (empty) | `true` builds the libvirt image, the flake attribute `libvirt-image` |
| `BUILD_OPERATORS` | No | (empty) | One operator name per line; each builds the flake attribute `<op>-operator-image` |
| `BUILD_COVER_OPERATORS` | No | (empty) | One operator name per line; each builds the flake attribute `<op>-operator-cover-image`, the coverage-instrumented variant |
| `GITHUB_WORKSPACE` | Yes | - | The checkout the flake is evaluated in; set by the runner |

The script writes the group `e2ebld` (gid 40000) and one build user per CPU (uids
from 40001) to the container's account files (`NIX_E2E_ETC`, `/etc` by default), then
builds the flake attributes `<name>-<rel_>-image` of every image (`<name>` the third
field of a line that has one), `ovn-image` with `BUILD_OVN`, `libvirt-image` with
`BUILD_LIBVIRT`, `<op>-operator-image` for each name of `BUILD_OPERATORS` and
`<op>-operator-cover-image` for each name of `BUILD_COVER_OPERATORS`, in one
`nix build` with `--option sandbox false`,
`--option build-users-group e2ebld` and one job per CPU. The builders, which run the setup code of every sdist the locks build, run as
those users: the runner mounts its Docker socket and the workspace into the container,
and a build user can neither open the socket nor write the workspace. Their uids are not
those of a host Nix daemon's build users. It then writes each image stream to
`.nix-e2e/<name>-<release>.tar` and appends `<name> <release>` to `.nix-e2e/images.txt`;
the ovn image is listed as `ovn <OVN_VERSION>`, the libvirt image as `libvirt latest`
an operator image as `<op>-operator latest` and a cover image as `<op>-operator cover`, the tag `docker load` prints for it. A line with four fields exits 1
with `ci-nix-build-e2e-images.sh: malformed line '<line>'`, a `BUILD_OVN` without
`OVN_VERSION` with `ci-nix-build-e2e-images.sh: BUILD_OVN is true but OVN_VERSION is
empty`, both before nix runs, and a missing attribute or a
failed build with nix's exit status; an empty image set prints
`ci-nix-build-e2e-images.sh: nothing to build` and exits 0. Nix substitutes from `cache.nixos.org` and, once the script's
`CACHIX_PUBLIC_KEY` constant names the key of the `cobaltcore` cache, from that cache.
Before anything else it adds the workspace to git's `safe.directory`, because the
container's root does not own the checkout, and its `EXIT` trap hands `.nix-e2e/` back
to the owner of the workspace. `tests/unit/ci/nix_e2e_build.bats` drives it with
stub `nix`, `git` and `nproc` binaries and scratch account files.

### hack/ci-collect-e2e-coverage.sh

Collects the operator coverage of an `e2e-operator`, `e2e-chaos` or `tempest` matrix
entry before its kind cluster is deleted ([Operator coverage](#operator-coverage)). The only
argument is the family, `e2e`, `chaos` or `tempest`, which names the profiles and
the Codecov flags.

| Environment Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `GITHUB_OUTPUT` | Yes | - | The output file `found`, `files` and `flags` go to |
| `GITHUB_STEP_SUMMARY` | No | stdout | The file the coverage table goes to |
| `KIND_CLUSTER` | No | `cobaltcore` | The kind cluster whose nodes hold the counters |
| `SCALE_DOWN` | No | `true` | `true` makes every manager flush once more before the copy; the jobs pass `false` on a cancelled run |

The script works in four steps:

1. Final flush. Under `SCALE_DOWN=true` it scales every Deployment whose `manager`
   container sets `GOCOVERDIR` to 0 replicas and waits up to 60 s per Deployment
   for its pods, selected by `.spec.selector.matchLabels`, to be deleted. Each
   manager flushes on SIGTERM. A failed `kubectl` call or a timeout prints a
   `::warning::` and the script carries on.
2. Copy. `docker cp` copies `/var/lib/cobaltcore-coverage` of every node
   `kind get nodes` lists to `_output/coverage/raw/<node>/`. A node without it prints a
   `::notice::` and is skipped.
3. Merge. Each operator directory, whose name must match `^[a-z][a-z0-9-]*$`, is
   gathered from every node and merged with `go tool covdata textfmt` into
   `<family>-<op>.out`. A set without a `covcounters.*` file, a failed merge and a
   profile with no line beyond `mode:` are skipped with a `::notice::` or
   `::warning::`.
4. Summary and outputs. The job summary gets `### Operator coverage (<family>)`
   and a row per profile: statements, covered statements and coverage of the
   blocks under `operators/<op>/`, without those of `internal/common`. With no
   profile it says `No operator coverage counters were collected.`
   `GITHUB_OUTPUT` gets `found=true|false`, `files` (the profiles, comma-joined,
   sorted by operator) and `flags` (`<family>-<op>` in the same order, then
   `<family>-common`).

It exits 1 for a family other than the three or a missing `GITHUB_OUTPUT`, and 0
in every other case. It removes the profiles and counters an earlier run left in
`_output/coverage`, because a self-hosted runner reuses its workspace.
`tests/unit/hack/ci_collect_e2e_coverage.bats` drives it with stub `kind`,
`docker`, `kubectl` and `go` binaries.

### hack/ci-resolve-ovn-version.sh

Prints the OVN version pinned in `images/ovn/source.json`. It reads the
`"version"` key with `jq` and writes the tag without its leading `v` to stdout,
so `v26.03.2` becomes `26.03.2`. The Nix build and `hack/nix-lock.sh` read the
file themselves; everywhere else in CI the script parses that key: the
`merge-ovn-image` job in `build-images.yaml`, the e2e jobs of this workflow,
`hack/ci-resolve-e2e-images.sh` and `tests/container-images/verify_ovn.sh` call
it.

| Environment Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `OVN_SOURCE` | No | `images/ovn/source.json` | Pin file whose `"version"` key is read |

Five cases make the script print an `::error::` annotation on stderr and exit
1: `jq` is not on `PATH`, the pin file does not exist, it is not valid JSON, it
has no `"version"`, or the value is not a `vX.Y.Z` tag. Annotations go to
stderr, so stdout carries the version and nothing else.

Usage:

```bash
hack/ci-resolve-ovn-version.sh
OVN_SOURCE=path/to/source.json hack/ci-resolve-ovn-version.sh
```

### hack/ci-run-tempest.sh

CI-specific Tempest execution wrapper that handles port-forwarding, config generation, and
Docker-based test execution. This is the CI counterpart to `hack/run-tempest.sh` (which
handles local execution including image building).

| Environment Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SERVICE` | No | `keystone` | Service under test |
| `CONFIG_DIR` | No | `tests/tempest/<SERVICE>-2026-1` | Directory containing `tempest.conf` template and include/exclude lists |
| `NAMESPACE` | No | `openstack` | Kubernetes namespace |
| `ADMIN_SECRET` | No | `keystone-admin` | Secret name holding admin password |
| `OUTPUT_DIR` | No | `_output/tempest` | Test output directory |
| `TEMPEST_IMAGE` | No | `c5c3/tempest:local` | Tempest container image |
| `SERVICE_K8S_NAME` | No | `<SERVICE>-tempest-2026-1` | K8s Service name for port-forwarding; the CI matrix passes its `service-k8s-name` entry for release-specific CR names (e.g. `keystone-tempest-2026-2`) |

The script:
1. Extracts the admin password from the Kubernetes secret
2. Sets up `kubectl port-forward` to the service and waits for readiness
3. Generates `tempest.conf` from the template, substituting endpoint and credentials
4. Runs Tempest in a Docker container with `--network host` and host-alias DNS entries
5. Converts subunit output to JUnit XML and checks for failures

Usage:

```bash
hack/ci-run-tempest.sh
SERVICE=keystone OUTPUT_DIR=_output/tempest hack/ci-run-tempest.sh
```

## Composite Action: create-kind-cluster

`.github/actions/create-kind-cluster/action.yaml`

A composite GitHub Action that creates the kind cluster for every cluster-bound
job. It replaces the bare `helm/kind-action` step those jobs used to carry. That
step creates a cluster and does nothing else, which is a problem on the
`self-hosted` runners, because they are reused between jobs.

**The failure it removes.** Nothing in the runner's teardown deletes a kind
cluster, and a job GitHub cancels mid-flight never reaches the post step that
would (every push to a pull request cancels the run in progress). Its node
containers outlive the job, and the next e2e job scheduled onto that host fails
within its first minute:

```text
ERROR: failed to create cluster: node(s) already exist for a cluster with the name "cobaltcore"
```

A leftover under another name fails the job differently. `hack/kind-config.yaml`,
`hack/kind-config-audit.yaml` and `hack/kind-config-multinode.yaml` bind the same
two host ports, so one stale control-plane node blocks every cluster on that
runner.

| Step | Description |
| --- | --- |
| 0 | Resolves the kind version: the `version` input, else the `KIND_VERSION="v<x.y.z>"` line of `hack/install-test-deps.sh`; a file without one fails the step |
| 1 | `helm/kind-action` with `install_only: true` and `ignore_failed_clean: true`: installs the pinned kind and kubectl binaries and registers the post-job `kind delete cluster` as a best-effort net, without creating anything |
| 2 | `hack/ci-create-kind-cluster.sh`: resets the runner through `hack/ci-reset-kind-cluster.sh`, creates the cluster, and retries a failed creation. Under `WITH_REGISTRY_CACHE=true` every attempt uses one rendered copy of `config` |

| Input | Default | Description |
| --- | --- | --- |
| `version` | `''` | kind version to install. Empty installs the `KIND_VERSION` of `hack/install-test-deps.sh`, and no caller passes one: that file is the one pin of kind |
| `cluster-name` | (required) | The cluster to create, and the one the post-job net aims at when a cancelled job never reaches its own teardown step |
| `config` | `''` | kind config file. Empty creates a cluster with no config, the way `hack/deploy-mgmt-cluster.sh` creates the management cluster |

**What the reset removes.** `hack/ci-reset-kind-cluster.sh` deletes every kind
cluster with node containers on the host, found through the
`io.x-k8s.kind.cluster` label kind stamps on them. `kind delete cluster` runs
first, because it also drops the cluster's kubeconfig entry. `docker rm -f` then
takes whatever survives, a node container kind itself no longer recognises
included. A leftover that survives both fails the step instead of letting the
creation hit the same error again. The registry pull-through caches of
`hack/deploy-infra.sh` carry a label of their own and stay.

That force-remove is retried, because the docker daemon rejects a removal whose
container it has not yet seen exit:

```text
Error response from daemon: cannot remove container "cobaltcore-control-plane": could not kill container: tried to kill container, but did not receive an exit event
```

The exit event arrives seconds later, so three attempts five seconds apart
(`KIND_RM_ATTEMPTS`, `KIND_RM_RETRY_DELAY`) separate that race from a container
that is genuinely stuck. The daemon's own message is printed either way.

Sweeping every cluster is safe because an e2e job owns its runner while it runs:
two clusters on one host contend for those host ports, so a cluster already there
when the job starts cannot belong to a job running alongside it. The sweep also
clears a stale `cobaltcore-mgmt` that `hack/deploy-mgmt-cluster.sh` would
otherwise adopt as an existing cluster. A job that creates a second cluster of
its own keeps it: the first reset in a job leaves a marker in `RUNNER_TEMP`, and
later resets remove only the cluster they are about to create.

**The retry.** A failed creation leaves its partial cluster on the host, so the
reset before the next attempt removes the partial cluster. Two attempts is the
default. A job that wants more sets `KIND_CREATE_ATTEMPTS` in its
own `env`, and `KIND_WAIT` overrides the 60s control-plane wait the same way.
Before each retry, and before the step fails for good, the script prints the node
containers on the host and the tail of their logs. The cluster never came up, so
`hack/ci-dump-diagnostics.sh` has no API server to read instead.

**The registry cache.** A job that sets `WITH_REGISTRY_CACHE: "true"` in its
`env` gets its cluster from a copy of `config` that carries the containerd
`config_path` patch. The script sources `hack/deploy-infra.sh` in a subshell
and calls its `render_kind_config`, so the patch is written in one place, and
then checks the copy for `/etc/containerd/certs.d`. The copy is a temporary
file that every attempt uses and that the script removes on exit. With the
flag and an empty `config` the step exits 2 with
`::error::WITH_REGISTRY_CACHE=true needs KIND_CONFIG: the mirror patch goes into that file.`
A render that fails, for example without mikefarah yq on the runner, exits 1
with `::error::rendering the kind config for the registry cache failed.`
before any cluster exists. Without the flag, `config` reaches kind as it is.

**The teardown.** Every cluster-bound job ends with a
`hack/ci-delete-kind-cluster.sh` step, guarded by `if: always()`. It runs the
same sweep at `KIND_RESET_SCOPE=all`, which needs no cluster name and therefore
covers the jobs that bring up two (`e2e-multicluster`). It is the last step of
the job, so `hack/ci-dump-diagnostics.sh` above it still reads a live cluster.

**It cannot fail a job.** A cluster that survives the teardown is a
`::warning::`, never a failure. Before the step existed, the deletion was left to
the post step of `helm/kind-action` — one `kind delete cluster`, no retry, and
its exit code is the job's. Run 34714006750 is what that cost: every suite of
`e2e-infra` passed, the post step then lost the race above, and a job with
nothing wrong in it was reported red. Nothing depends on the deletion succeeding
right then. The reset in front of the next job on that runner clears whatever is
left, and the runner's own job-completed hook usually gets there first.

Usage in a workflow job:

```yaml
- name: Create kind cluster
  uses: ./.github/actions/create-kind-cluster
  with:
    config: hack/kind-config.yaml
    cluster-name: ${{ env.KIND_CLUSTER }}

# ... every other step of the job ...

- name: Delete kind cluster
  if: always()
  run: hack/ci-delete-kind-cluster.sh
```

Pinned by four shell suites:
`tests/unit/ci/create_kind_cluster_wiring.bats` asserts that no job creates a
cluster on its own and that every job that creates one ends with the teardown,
`tests/unit/hack/ci_reset_kind_cluster.bats` covers the sweep,
`tests/unit/hack/ci_create_kind_cluster.bats` covers the creation, its
retry and the registry-cache render, and
`tests/unit/hack/ci_delete_kind_cluster.bats` covers the teardown.

## Composite Action: setup-test-deps

`.github/actions/setup-test-deps/action.yaml`

A composite GitHub Action that encapsulates the shared cache + `make install-test-deps`
step used by every job that needs the pinned `chainsaw`/`flux`/`kind`/`kubectl` binaries.
Extracted so the cache key, `restore-keys:`, and `PATH` wiring live in one place:
`setup-e2e-infra` (cluster-bound jobs) and the lightweight `chainsaw-lint` job both
consume this and inherit any future tweaks (key bump, additional pinned tool) for free.

| Step | Description |
| --- | --- |
| 1 | Restores `$HOME/.local/bin` from cache, keyed on the hash of `hack/install-test-deps.sh` (auto-invalidates when any pinned tool version changes) |
| 2 | Runs `make install-test-deps` (no-op on cache hit thanks to the script's skip-if-correct-version logic) and appends `~/.local/bin` to `GITHUB_PATH` |

The action takes no inputs.

## Composite Action: setup-e2e-infra

`.github/actions/setup-e2e-infra/action.yaml`

A composite GitHub Action that encapsulates the shared Flux CLI + test dependencies +
infrastructure deployment sequence used by every `e2e-*` job and the `tempest` job. This
replaces a step sequence duplicated in each of those jobs with a single `uses:`
reference.

**Prerequisite:** A kind cluster must already exist (the action sets `SKIP_KIND_CREATE=true`
internally).

| Step | Description |
| --- | --- |
| 1 | Installs Flux CLI via `fluxcd/flux2/action@v2` (SHA-pinned) |
| 2 | Delegates to the `setup-test-deps` composite action (cache restore + `make install-test-deps` + `PATH` wiring) |
| 3 | Runs `make deploy-infra` with `SKIP_KIND_CREATE=true` |

Usage in a workflow job:

```yaml
- name: Setup E2E infrastructure
  uses: ./.github/actions/setup-e2e-infra
```

The action takes no inputs. All configuration is handled by existing Makefile targets and
environment variables.

The `Deploy infrastructure stack` step threads the opt-in flags `WITH_CHAOS_MESH`,
`WITH_PROMETHEUS`, `WITH_OVN_KERNEL_MODULES`, `WITH_NFS`, `WITH_METRICS_SERVER`,
`WITH_VPA` and `WITH_MESSAGING` from the calling step's `env`; an unset flag
reaches `hack/deploy-infra.sh` empty and takes its `false` default. It also
threads `WITH_REGISTRY_CACHE`, which `e2e-chaos` and `e2e-chaos-random` set in
their job `env`, because the create-kind-cluster action reads it as well.
`WITH_VPA=true` implies `WITH_METRICS_SERVER=true` inside the script, whatever
the calling step sets.

## Composite Action: load-e2e-images

`.github/actions/load-e2e-images/action.yaml`

A composite GitHub Action that pulls pre-built E2E images from GHCR and re-tags them
to their canonical local references so downstream `kind load docker-image` calls work
unchanged. Shared between the `tempest` job and every `e2e-*` job except `e2e-infra` and
`e2e-bgp-fabric`.

| Step | Description |
| --- | --- |
| 1 | The `registry-login` composite action authenticates to GHCR using the workflow's `GITHUB_TOKEN` |
| 2 | For each input ref, `docker pull` the reference `image-map` gives for it, then `docker tag` to the canonical local ref |

The map holds one of two forms per ref: `<repo>:e2e-<run-id>-<tag>` for an image this
run built, or `<repo>@sha256:...` for one it reused from `main`. A ref the map does
not carry falls back to the run-scoped tag, and so does every ref when `image-map` is
left empty. A malformed map fails the step before the first pull. With
`operator-variant: cover`, a ref that ends in `-operator:dev` is looked up, with the
same fallback, as the same repository's `cover` tag, and the pulled image is tagged
as the `:dev` ref, so the job's `kind load` and deploy lines stay as they are.

| Input | Default | Description |
| --- | --- | --- |
| `run-id` | `${{ github.run_id }}` | Run ID used as the tag prefix (`e2e-<run-id>-`) |
| `images` | (required) | Multiline list of canonical local refs (e.g. `ghcr.io/c5c3/keystone:2026.1`); blank/comment lines are ignored |
| `image-map` | `''` | The `image-map` output of `build-e2e-images`; empty means pull every ref by run-scoped tag |
| `operator-variant` | `''` | Empty, or `cover` to fill every `<repo>-operator:dev` ref from `<repo>-operator:cover`; any other value fails the step before the first pull. `e2e-operator`, `e2e-chaos` and `tempest` pass `cover` |
| `registry` | `ghcr.io` | Registry to authenticate against |
| `username` | `${{ github.actor }}` | Login user |
| `password` | `${{ github.token }}` | Login token |

Usage in a job of a workflow `ci.yaml` calls, which receives the map as its
`image-map` input:

```yaml
- name: Load E2E images
  uses: ./.github/actions/load-e2e-images
  with:
    image-map: ${{ inputs.image-map }}
    images: |
      ${{ env.IMAGE_PREFIX }}/keystone-operator:dev
      ${{ env.IMAGE_PREFIX }}/keystone:2026.1
```

GH-310 replaced the previous `actions/download-artifact` + `zstd | docker load`
sequence: the 355 MB single-blob artifact intermittently timed out at the
five-minute window (`actions/download-artifact` has no built-in retry on a stalled
download). Layer-level pull retries plus the GHCR CDN dramatically reduce the
failure rate.

## Composite Action: tests/deploy-keystone-controlplane-operators

`.github/actions/tests/deploy-keystone-controlplane-operators/` deploys what a
ControlPlane with Keystone and Horizon alone needs, in this order: the
keystone-operator into `keystone-system`, the horizon-operator into
`horizon-system`, the Glance and Placement CRDs, and the c5c3-operator into
`c5c3-system`. The c5c3 manager Owns() and Watches() the Keystone, Horizon,
Glance, GlanceBackend and Placement kinds, and an informer for a kind whose CRD
is absent never syncs, so the elected leader would die on its cache-sync timeout;
neither suite declares `services.glance` or `services.placement`, so their CRDs are
enough. Each operator goes through `hack/ci-deploy-operator.sh`, which reads
`IMAGE_PREFIX` and the rest of its input from the job's environment.

`e2e-controlplane-sso` and `e2e-external-keystone` call it after deploying K-ORC,
and keep their suite runs and diagnostics as steps of their own. Its five steps
show as one step of the job; the log groups them by name. The `tests_controlplane_sso`
and `tests_external_keystone` filters list the action, so an edit to it runs both
jobs.

## How the Pieces Fit Together

The E2E jobs follow a common pattern with shared components:

```
1. Checkout + Go setup + kind cluster creation     (workflow steps)
2. Pull pre-built images from GHCR                  (load-e2e-images composite action)
3. Load images into kind                            (workflow steps)
4. Deploy infrastructure                            (setup-e2e-infra composite action)
5. Deploy operator                                  (hack/ci-deploy-operator.sh)
6. Run tests                                        (chainsaw / hack/ci-run-tempest.sh)
7. Dump diagnostics                                 (hack/ci-dump-diagnostics.sh)
8. Upload artifacts                                 (workflow steps)
```

Image building is centralised in `build-e2e-images`, which runs once before the E2E jobs
and pushes the images it built to GHCR under a run-scoped tag. An image it reused from
`main` is pulled by digest and carries no run-scoped tag. The `e2e-infra` and
`e2e-bgp-fabric` jobs use steps 1, 4, 6-8 (no operator or service images needed). The
`tempest` job and every `e2e-*` job except those two use all steps, pulling their required images from GHCR via
`load-e2e-images`. The `e2e-chaos` job uses a chaos-specific Chainsaw config
(`tests/e2e-chaos/chainsaw-config.yaml`) and test directory (`tests/e2e-chaos/`). The
`tempest` job additionally deploys a Keystone CR before running `hack/ci-run-tempest.sh`
instead of Chainsaw. The `cleanup-e2e-tags` job prunes the run-scoped tags after every
consumer finishes.

## Go Setup Convention

All Go-based jobs use `actions/setup-go@v7` with:

```yaml
go-version-file: go.work
```

This reads the Go version from `go.work` (currently Go 1.27.5), with no
hardcoded `go-version` value. The repository root contains `go.work` (not `go.mod`) because the
project uses a Go Workspace with multiple modules (`internal/common`, `operators/keystone`,
`operators/c5c3`). Module dependency caching is enabled by default in
`actions/setup-go@v7`.

## Concurrency

The workflow uses a concurrency group scoped per-branch per-workflow:

```yaml
concurrency:
  group: ${{ github.event_name == 'pull_request' && github.event.action == 'labeled' && !startsWith(github.event.label.name, 'ci:') && github.event.label.name != 'run-chaos' && format('noop-{0}', github.run_id) || format('{0}-{1}-{2}', github.ref, github.workflow, github.event_name) }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}
```

For pull requests, pushing new commits cancels any in-progress CI run for that same PR
branch, preventing wasted CI resources on outdated code. For pushes to `main`, in-progress
runs are **not** cancelled, ensuring every merge commit is fully validated. Different
branches do not cancel each other's runs.

Applying a label that does not steer CI used to cancel the run in flight and start
it again from scratch, because every `labeled` event landed in the branch's group.
Such an event now gets a group of its own, keyed on the run id, and the `changes`
job resolves it to nothing; the run costs one `ubuntu-latest` runner for about
twenty seconds. A `ci:*` label (or `run-chaos`) stays in the branch's group and is
meant to supersede the run in flight, since it asks for jobs that run did not
schedule.

The group names the event, so a scheduled run (`refs/heads/main-CI-schedule`) and a
dispatched run never join main's push group (`refs/heads/main-CI-push`). GitHub
keeps one pending run per group and cancels the older pending one, so a night in
main's push group would delay main's publish jobs or be cancelled by the next push.
Neither event cancels a run in flight: a second dispatch waits for the first.

The `Operator Upgrade` workflow (`.github/workflows/operator-upgrade.yaml`) has a
group of its own, `operator-upgrade-main`, with `cancel-in-progress: true`: a newer
successful completion of a CI or Build Images push run on `main` cancels the upgrade
run in flight, and main's CI runs never wait for it. Every completion starts a run,
so a run whose jobs the `resolve` guards skip (a failed run, a fork's run) gets a
group keyed on its run id and cancels nothing.

## Action Pinning

All GitHub Actions are referenced by full SHA hash with a trailing version
comment:

```yaml
- uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7
  with:
    persist-credentials: false
```

This prevents supply chain attacks via mutable tag retargeting and provides audit
traceability. The version comment preserves human readability.

Two more conventions hold for every workflow and composite action:

- Every `actions/checkout` step sets `persist-credentials: false`, so the token of
  the job is not written into the git configuration of the workspace.
- No `run:` script holds a `${{ }}` expansion. A step passes a value through its
  `env:`, and the script reads the variable, quoted: `"${KIND_CLUSTER}"` for an
  `env.*` value, a `MATRIX_<KEY>` entry of the step's `env:` for a matrix value.

`tests/unit/ci/actions_conventions.bats` enforces the pin and both conventions.
[CI Security Model](ci-security.md) describes the trust model they belong to and the
repository settings that require SHA pinning.

## SPDX Header

The file starts with the standard SPDX license header:

```text
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
---
```

## Codecov Configuration

`.codecov.yml` defines coverage status checks and component-level thresholds.

### Ignored Paths

The top-level `ignore` block drops generated code from every coverage
denominator (project, patch, and component targets):

| Pattern | Reason |
| --- | --- |
| `**/zz_generated*.go` | controller-gen DeepCopy plumbing — mechanically generated, no hand-written logic to test. Counting it understates real coverage, notably for the `webhooks` component (target 90%), whose `api/` paths include the generated deepcopy file. |

This mirrors the lint exclusion of the same files (see the note above the
`verify-codegen` job).

### Status Checks

| Check | Target | Description |
| --- | --- | --- |
| Project | `auto` (threshold: 1%) | Overall coverage must not decrease by more than 1% |
| Patch | `90%` | New/changed lines in a PR must meet 90% coverage |

Both statuses list their `flags`: the 22 `unit-*` and `integration-*` flags. The
`e2e-*`, `chaos-*` and `tempest-*` flags show in the pull request comment and the flag
and file views, and no status counts them.

`fail_ci_if_error: false` is set on each `codecov/codecov-action` step in the workflow
(not in `.codecov.yml`, where it is not a valid key) because fork PRs do not have access
to `CODECOV_TOKEN`. This prevents CI from failing due to upload issues on forks.

### Flag Management

The `flag_management` section in `.codecov.yml` links CI-uploaded flags to coverage tracking
rules. Flags follow the `<prefix>-<target>` naming convention with five prefixes, `unit`,
`integration`, `e2e`, `chaos` and `tempest`, and the CI matrix targets (`common`,
`keystone`, `c5c3`, `horizon`, `glance`, `placement`, `barbican`, `ovn`, `neutron`,
`cinder`, `nova`).
Each flag has `carryforward: true`, which ensures that when only a subset of flags is
uploaded (e.g., only one operator changed), the missing flags carry forward their
last-known coverage instead of reducing the total.

Defined flags:

| Flag | Paths | Source |
| --- | --- | --- |
| `unit-common` | `internal/common/` | `test` job, `common` matrix leg |
| `unit-keystone` | `operators/keystone/` | `test` job, `keystone` matrix leg |
| `unit-c5c3` | `operators/c5c3/` | `test` job, `c5c3` matrix leg |
| `unit-horizon` | `operators/horizon/` | `test` job, `horizon` matrix leg |
| `unit-glance` | `operators/glance/` | `test` job, `glance` matrix leg |
| `unit-placement` | `operators/placement/` | `test` job, `placement` matrix leg |
| `unit-barbican` | `operators/barbican/` | `test` job, `barbican` matrix leg |
| `unit-ovn` | `operators/ovn/` | `test` job, `ovn` matrix leg |
| `unit-neutron` | `operators/neutron/` | `test` job, `neutron` matrix leg |
| `unit-cinder` | `operators/cinder/` | `test` job, `cinder` matrix leg |
| `unit-nova` | `operators/nova/` | `test` job, `nova` matrix leg |
| `integration-common` | `internal/common/` | `test-integration` job, `common` matrix leg |
| `integration-keystone` | `operators/keystone/` | `test-integration` job, `keystone` matrix leg |
| `integration-c5c3` | `operators/c5c3/` | `test-integration` job, `c5c3` matrix leg |
| `integration-horizon` | `operators/horizon/` | `test-integration` job, `horizon` matrix leg |
| `integration-glance` | `operators/glance/` | `test-integration` job, `glance` matrix leg |
| `integration-placement` | `operators/placement/` | `test-integration` job, `placement` matrix leg |
| `integration-barbican` | `operators/barbican/` | `test-integration` job, `barbican` matrix leg |
| `integration-ovn` | `operators/ovn/` | `test-integration` job, `ovn` matrix leg |
| `integration-neutron` | `operators/neutron/` | `test-integration` job, `neutron` matrix leg |
| `integration-cinder` | `operators/cinder/` | `test-integration` job, `cinder` matrix leg |
| `integration-nova` | `operators/nova/` | `test-integration` job, `nova` matrix leg |
| `e2e-<target>` | `internal/common/` for `e2e-common`, `operators/<target>/` otherwise | `e2e-operator` job, one upload per matrix entry, naming every operator it deployed |
| `chaos-<target>` | `internal/common/` for `chaos-common`, `operators/<target>/` otherwise | `e2e-chaos` job, one upload per matrix entry, naming every operator it deployed |
| `tempest-<target>` | `internal/common/` for `tempest-common`, `operators/<target>/` otherwise | `tempest` job, one upload per matrix entry, naming every operator it deployed |

An e2e, chaos or Tempest upload carries the profile of every operator a matrix entry
deployed, and each profile holds the blocks of `internal/common` too. Every flag of
the upload applies to all of its profiles, and the flag's `paths` keep the files of
its own tree: `e2e-keystone` those under `operators/keystone/`, `e2e-common` those
under `internal/common/`.

### Component Thresholds

Each component is tracked independently on the Codecov dashboard:

| Component | Paths | Target | Rationale |
| --- | --- | --- | --- |
| `common` | `internal/common/**` | 80% | Shared library code underpinning all operators |
| `controllers` | `operators/*/internal/controller/**` | 70% | Controller reconciliation logic (envtest-dependent paths harder to cover) |
| `webhooks` | `operators/*/api/**` | 90% | Webhook validation/defaulting (incorrect admission logic causes silent data corruption) |

Each component sets `flag_regexes` `^unit-` and `^integration-`, so its status counts
the unit and integration flags alone.

## Makefile Targets

The CI workflow depends on several Makefile targets:

### image

Builds the operator image, the flake attribute `<operator>-operator-image`, with Nix
and flakes ([Nix Image Build](./nix-image-build.md#build-and-load-locally)), loads it
into Docker as `<operator>-operator:latest` and tags it `IMG`.

```
make image OPERATOR=keystone [IMG=custom:tag]
```

The `IMG` variable controls the image tag, defaulting to
`ghcr.io/c5c3/<operator>-operator:latest`. The `OPERATOR` variable is required. The
CI workflow does not call the target: `build-e2e-images` and `build-and-push` build the
flake attribute directly.

### helm-package

Packages the operator Helm chart from
`operators/<operator>/helm/<operator>-operator/`.

```
make helm-package OPERATOR=keystone [CHART_VERSION=1.2.3]
```

When `CHART_VERSION` is set, it overrides the version in the chart's `Chart.yaml`. The
packaged `.tgz` is output to the current directory. The `OPERATOR` variable is required.

### test-common

Runs unit tests for `internal/common` only, producing a single coverage profile.

```
make test-common
```

Produces `cover-unit-common.out`. Used by the `common` matrix leg in the `test` CI job to
deduplicate common coverage into a single upload.

### test-operator

Runs unit tests for a single operator without `internal/common`.

```
make test-operator OPERATOR=keystone
```

Produces `cover-unit-<operator>.out`. Used by operator matrix legs in the `test` CI job.
The `OPERATOR` variable is required.

### test-integration

Runs envtest-based integration tests (tagged with `//go:build integration`) for operators.
Requires `setup-envtest` to be installed.

```
make test-integration [OPERATOR=keystone]
```

Sets `KUBEBUILDER_ASSETS` via `setup-envtest use <pinned-k8s-version> -p path`, then runs
`go test -tags=integration` for each operator module. Produces
`cover-integration-<operator>.out` files. Without `OPERATOR`, runs for all operators in
the `OPERATORS` list.

### test-integration-common

Runs envtest-based integration tests for `internal/common` only.

```
make test-integration-common
```

Sets `KUBEBUILDER_ASSETS` via `setup-envtest use <pinned-k8s-version> -p path`, then runs
`go test -tags=integration ./internal/common/...`. Produces `cover-integration-common.out`.
Used by the `common` matrix leg in CI to meet the 80% codecov target for `internal/common/`.

## Dependencies on Prior Features

The CI workflow depends on the following artifacts:

| Artifact | Used by | Purpose |
| --- | --- | --- |
| `Makefile` (`lint` target) | `lint` job | Iterates over `OPERATORS` variable to run golangci-lint per module |
| `Makefile` (`test-common` target) | `test` job (`common` leg) | Runs unit tests for `internal/common` with coverage profile |
| `Makefile` (`test-operator` target) | `test` job (operator legs) | Runs unit tests for a single operator with coverage profile |
| `Makefile` (`test-integration` target) | `test-integration` job (operator legs) | Runs envtest integration tests per operator with coverage profiles |
| `Makefile` (`test-integration-common` target) | `test-integration` job (`common` leg) | Runs envtest integration tests for `internal/common` with coverage profile |
| `Makefile` (`image` target) | none, the local build only | Builds and loads an operator image; `build-e2e-images` builds the flake attribute through `hack/ci-nix-build-e2e-images.sh` |
| `Makefile` (`nix-lock-check-operators` target) | `verify-codegen` job | Checks the operator vendor hashes against the Go module files |
| `Makefile` (`helm-package` target) | `helm-push` job | Packages operator Helm charts |
| `.golangci.yml` | `lint` job | Provides linter configuration (enabled linters, exclusion rules, timeout) |
| `go.work` | All Go-based jobs | Provides the Go version for `actions/setup-go@v7` |
| `hack/*.sh` | `shellcheck` job | Shell scripts validated by shellcheck |
| `tests/lab/bgp-fabric/*.sh`, `tests/lab/bgp-fabric/*/setup.sh` | `shellcheck` job | The BGP fabric lab's runner and box entrypoints, validated by shellcheck |
| `tests/e2e-bgp-fabric/*/*.sh` | `shellcheck` job | The node and peer scripts of the BGP fabric suite, validated by shellcheck |
| `tests/e2e-ovn-overlay/*/*.sh` | `shellcheck` job | The peer, router, namespace and client scripts of the OVN overlay suites, validated by shellcheck |
| `.codecov.yml` | Codecov integration | Component-level coverage thresholds |
| `hack/ci-dump-diagnostics.sh` | every `e2e-*` job and the `tempest` job | Shared diagnostic dump |
| `hack/ci-nix-build-e2e-images.sh` | `build-e2e-images` job, in the `nixos/nix` container | Builds the Nix-built operator, service, nova-compute, Tempest, ovn, libvirt and federation proxy images and writes their streams to `.nix-e2e/` |
| `flake.nix`, `flake.lock`, `nix/locks/` | `build-e2e-images` job | The flake the e2e images are built from |
| `hack/ci-deploy-korc.sh` | `e2e-operator` (c5c3 leg), `e2e-controlplane`, `e2e-controlplane-sso`, `e2e-autoscaling`, `e2e-external-keystone` jobs | Applies K-ORC from an authenticated clone at the pinned commit |
| `hack/ci-deploy-operator.sh` | the `tempest` job and every `e2e-*` job except `e2e-infra` and `e2e-bgp-fabric` | Deploys operator via Helm; `e2e-controlplane` sets `OPERATOR_REPLICAS=1` |
| `hack/ci-fetch-released-operator.sh`, `hack/ci-operator-upgrade-leg.sh` | `e2e-operator-upgrade.yaml` | Fetch the pinned baseline chart and image; name what an operator's upgrade suite loads and deploys |
| `hack/ci-read-chart-version.sh` | `merge-operator-images`, `hack/ci-fetch-released-operator.sh`, `hack/ci-operator-upgrade-main-matrix.sh` | Prints the version a `Chart.yaml` or a `baseline.yaml` pin names |
| `hack/ci-cosign-sign.sh` | `merge-operator-images`, `helm-push`, `helm-push-target-cluster` jobs | Signs one digest reference with cosign and verifies the signature against the workflow identity ([Cosign Signing](#cosign-signing)) |
| `hack/ci-operator-upgrade-main-matrix.sh` | `operator-upgrade.yaml` | Selects the operators a push to `main` published whose pin is frozen, and maps the images their suites load |
| `hack/ci-ensure-disk-space.sh` | `e2e-chaos` job, `multinode` entry | Prunes every unused image and the build cache when the runner's Docker disk has less free than the entry needs, and fails when it is still short |
| `hack/ci-check-node-budget.sh` | `e2e-controlplane` job, through the full-chain suite's Link 6z | Fails when the pods on the kind node request more than 4000m CPU or 16Gi memory |
| `hack/ci-vpa-recommendations.sh` | `e2e-controlplane`, `e2e-controlplane-sso`, `tempest` jobs under `ci:measure-sizing`, and by hand in the [lab measurement](../testing/sizing-calibration.md#lab-measurement) | Records the VPA recommendations of the `openstack` workloads for the [sizing measurement](#sizing-measurement); its `prepare` subcommand removes the MariaDB scale subresource on the lab, which refuses `WITH_VPA=true` |
| `hack/ci-run-tempest.sh` | `tempest` job | Runs Tempest API tests |
| `.github/actions/setup-test-deps/` | `chainsaw-lint` job, `setup-e2e-infra` composite action | Composite action for testdeps cache + `make install-test-deps` |
| `.github/actions/setup-e2e-infra/` | every `e2e-*` job and the `tempest` job | Composite action for infra setup |
| `.github/actions/load-e2e-images/` | the `tempest` job and every `e2e-*` job except `e2e-infra` and `e2e-bgp-fabric` | Composite action that pulls run-scoped GHCR tags and re-tags them to canonical local refs (GH-310) |
| `hack/ghcr-prune-stale-versions.py` | `cleanup-e2e-tags` job, `cleanup-images.yaml` | Deletes GHCR package versions that carry no keeper tag; resolves multi-arch children and cosign referrers first |
| `hack/ci-generate-cleanup-matrix.sh` | `changes` job, `cleanup-images.yaml` | Derives the GHCR package lists from `images/` and `operators/` |
| `tests/e2e-chaos/chainsaw-config.yaml` | `e2e-chaos` job | Chaos-specific Chainsaw configuration |

:::
