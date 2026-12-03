---
title: CI Security Model
quadrant: infrastructure
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

::: v-pre

# CI Security Model

This page describes who can run code on the CI runners of the `C5C3/cobaltcore`
repository, which refs publish and sign artifacts, how the workflows handle tokens,
and the repository settings the model relies on. The workflow files carry the rules
that a pull request can change; the shell unit tests under `tests/unit/ci/` check
each of them on every pull request. The repository settings sit outside the tree:
a maintainer applies them with the commands under
[Repository settings](#repository-settings).

## Fork pull requests

A pull request from a fork runs its jobs on GitHub-hosted runners only. It keeps `lint`, `shellcheck`, `test`, `test-race`,
`govulncheck`, `verify-codegen`, `test-shell`, `actionlint`, `zizmor` and the other
checks of `ci.yaml`. It skips `test-integration`, `build-e2e-images` and every E2E
job.

Every job with `runs-on: self-hosted` states the condition that keeps a fork off in
its own `if:`, never through a `needs` chain:

| Trigger of the workflow that runs the job | Clause the job's `if:` holds |
| --- | --- |
| `pull_request` | `github.event.pull_request.head.repo.fork != true` |
| `workflow_run` | `github.event.workflow_run.head_repository.full_name == github.repository` |
| `schedule`, `workflow_dispatch`, `push` only | none |

A job of a `workflow_call` workflow, such as `ci-e2e-operator.yaml`, is checked in
the place of each job that calls it. On a `schedule` or `workflow_dispatch` event
`github.event.pull_request` is null, so the fork clause reads true and the nightly
chaos run starts as before. `performance.yaml` runs on a schedule and on a dispatch
only and needs no clause.

`tests/unit/ci/self_hosted_fork_guard.bats` finds the self-hosted jobs in the tree
and fails on a job that lacks the clause its triggers require, naming the job and
its file. A job counts as self-hosted when its `runs-on:` names a runner group,
names `self-hosted`, or holds a label that is neither a GitHub-hosted image
(`ubuntu-*`, `windows-*`, `macos-*`) nor an expression. A runner chosen through an
expression without the word `self-hosted`, such as `${{ matrix.runner }}`, is not
seen. A trigger the table does not list fails the check as well, until the
table and the test gain a row for it. It also fails on a tree without a
self-hosted job and on a self-hosted `workflow_call` workflow that no job calls,
which would otherwise pass on nothing. The test reads the jobs with mikefarah `yq`
and fails, instead of skipping, where `yq` is missing or another tool.

`operator-upgrade.yaml` runs on `workflow_run`, which fires for the runs of pull
requests too, a fork's included. Both of its jobs, `resolve` and the self-hosted
`upgrade`, state that the triggering run was a successful `push` run of this
repository:

```yaml
if: |
  github.event.workflow_run.event == 'push' &&
  github.event.workflow_run.conclusion == 'success' &&
  github.event.workflow_run.head_repository.full_name == github.repository &&
  needs.resolve.outputs.has-operators == 'true'
```

A maintainer runs the self-hosted jobs for a fork's change by pushing its branch to
this repository. The Codecov project status of a fork's pull request counts the
`unit-*` flags alone, since the `integration-*` flags that `.codecov.yml` lists come
from `test-integration`.

## Runner trust model

The repository author answered these points on 2026-12-01:

- The eight runners `ogrm-c5c3-001` to `ogrm-c5c3-008` are long-lived hosts that
  `B42Labs/openstack-github-runner-manager` builds. They are not rebuilt between
  jobs, so the Docker images, caches and files of the runner user stay from one job
  to the next.
- The runner user has passwordless `sudo` and a Docker daemon, and egress is
  unrestricted. The hosts hold no kubeconfigs, SSH keys, registry logins or other
  persistent credentials.
- The runners are registered at repository level. A move to an organization runner
  group is not planned.
- The organization values `two_factor_requirement_enabled: false` and
  `members_can_create_public_repositories: true` come from the API, are not
  confirmed by an organization owner, and stay as they are.

A job leaves state behind on a host that the next job inherits, a scheduled run on
`main` included. The trust boundary of the self-hosted runners is therefore write
access to the repository. The fork clauses above and the
[fork approval policy](#fork-approval) keep everyone else off them.

## Publishing refs and signature identities

Development images, versioned components and distribution releases have separate publishing jobs.

| Workflow | Publishes on | Condition |
| --- | --- | --- |
| `ci.yaml` development images | a push to `main` | `build-and-push` and `merge-operator-images` require both the push event and the main ref |
| `component-release.yaml` | a distribution candidate dispatch on `release/X.Y` | `plan` checks the upstream repository, dispatch event and release branch. Main pushes have a read-only pending-version job |
| `ci.yaml` distributions | a dispatch on `release/X.Y`, or on `promote/X.Y` for stable only | `candidate-state` checks the repository, event, branch prefix and mode. The release configuration checks the numeric series. `github-release` requires the resulting version |
| `build-images.yaml` | a push or a dispatch on `main` or `stable/**` | each of the nine merge jobs requires `github.event_name != 'pull_request' && (github.ref == 'refs/heads/main' \|\| startsWith(github.ref, 'refs/heads/stable/'))` |

A dispatch of `build-images.yaml` on any other ref skips the `changes` job, which
every image job needs. A `v*` tag push runs `test-shell` in `ci.yaml` and skips
publishing. The [rulesets](#rulesets) below describe the original targets for
`main`, `stable/**` and the `v*` tags. Before enabling automated releases,
protect the release and promotion branches and allow the release identity to
create its tags. The example tag-creation ruleset grants bypass only to human
roles, so it would block distribution tags created with the workflow token.
`tests/unit/ci/publish_refs.bats` pins the triggers and every condition in the
table.

A cosign signature carries the workflow file and the ref of the run that made it,
so a consumer checks the exact identity:

| Artifact | Certificate identity |
| --- | --- |
| Development operator image, or an adopted legacy image or chart | `https://github.com/C5C3/cobaltcore/.github/workflows/ci.yaml@refs/heads/main` |
| Newly versioned operator image or owned chart | `https://github.com/C5C3/cobaltcore/.github/workflows/component-release.yaml@refs/heads/release/X.Y`, with the series that published the component |
| Service or release-independent image, published on `main` | `https://github.com/C5C3/cobaltcore/.github/workflows/build-images.yaml@refs/heads/main` |
| Service or release-independent image, published on a stable branch | `https://github.com/C5C3/cobaltcore/.github/workflows/build-images.yaml@refs/heads/stable/2026.1`, with the name of the branch |

```bash
cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/C5C3/cobaltcore/.github/workflows/build-images.yaml@refs/heads/main \
  "ghcr.io/c5c3/keystone@${DIGEST}"
```

[Cosign Signing](ci-workflow.md#cosign-signing) and
[Verifying Signatures](build-images-workflow.md#verifying-signatures) describe the
signing of each workflow.

## Tokens, credentials and permissions

The binary cache token reaches the protected refs only. Every job that sets up Nix
passes the token in this form:

```yaml
cachix-auth-token: ${{ github.event_name != 'pull_request' && (github.ref == 'refs/heads/main' || startsWith(github.ref, 'refs/heads/stable/')) && secrets.CACHIX_AUTH_TOKEN || '' }}
```

A pull request and every other ref get the empty string and read the `cobaltcore`
cache without writing to it. The repository has no `CACHIX_AUTH_TOKEN` secret yet.
The day it is created, it is created as an environment secret whose deployment
branch rules allow `main` and `stable/**`, and every job that passes it gets an
`environment:` key, as the [Binary cache](nix-image-build.md#binary-cache) section of
Nix Image Build says.

The workflows follow four further conventions:

- Every `actions/checkout` step sets `persist-credentials: false`, so no token lies
  in the git configuration of the workspace for a later step to read. The path filter and the component ancestry check fetch from the public repository.
  The component adoption and publication steps pass `GH_TOKEN` to the GitHub CLI
  credential helper for their tag push. The
  scripts that clone another repository, `hack/ci-deploy-korc.sh`,
  `hack/nix-lock.sh` and `make install-bats`, never used the checkout token:
  `hack/ci-deploy-korc.sh` takes its token from `GITHUB_TOKEN` in the step's `env:`.
- No `run:` script of a workflow or a composite action holds `${{`. GitHub pastes an
  expansion into the script before the shell parses it, so a value with shell syntax
  in it runs as code. A step passes the value through its `env:` and the script
  quotes the variable: `${{ env.NAME }}` becomes `"${NAME}"`, `${{ matrix.key }}`
  becomes `MATRIX_KEY` in the step's `env:`, and `${{ github.run_id }}` becomes the
  runner's `"${GITHUB_RUN_ID}"`. Where the word holds a glob, only the variable is
  quoted, as in `"${MATRIX_CONFIG_DIR}"/*-nova-cr.yaml`.
- The top-level `permissions:` of a workflow grants no write scope; the job that
  writes declares it. A job-level block replaces the top-level one whole, so it
  repeats the read scopes it needs. A `workflow_call` workflow such as
  `ci-build-e2e-images.yaml` declares at its top level what its caller grants and is
  exempt. In `deploy-docs.yaml` the `build` job, which runs `npm ci`, holds
  `contents: read` alone, and `deploy` holds `pages: write` and `id-token: write`
  and runs GitHub's Pages actions only.
- Every external `uses:` names a commit SHA with a version comment, or an image
  digest for a `docker://` step, and `.github/CODEOWNERS` assigns `.github/`, the
  `Makefile`, `hack/`, `scripts/`, the flake, `nix/` and `renovate.json` to the code
  owner.

`tests/unit/ci/actions_conventions.bats` checks each convention and names the file,
the job and the step that breaks one. The checks that read the steps with `yq` skip
with "mikefarah yq is not installed" where `yq` is another tool; `test-shell` runs on
`ubuntu-latest`, which ships mikefarah's.

## Workflow linting

Two jobs of `ci.yaml` lint every change under `.github/`.
[`actionlint`](ci-workflow.md#actionlint) checks the workflows for correctness and
runs shellcheck over every `run:` script. [`zizmor`](ci-workflow.md#zizmor) audits
the workflows and composite actions for security findings, offline, and fails on a
finding of any severity. Both binaries are pinned and checksummed, and a Renovate
bump fails the checksum until the pinned sha256 moves with the version.

zizmor accepts these findings, each with its reason. The code owner of `.github/`
reviews an entry when the condition in the last column changes.

| Audit | Scope | Reason | Revisit when |
| --- | --- | --- | --- |
| `self-repository` | disabled in `.github/zizmor.yml` | A style migration of the local references to the `$/...` syntax, not a trust finding | the tests that pin `./.github/...` references move |
| `cache-poisoning` | `ci.yaml`, in `.github/zizmor.yml` | The nine jobs that restore a cache run on `pull_request` only, and no publishing job restores one; `publish_refs.bats` enforces the latter | a job on `push` or a tag restores a cache |
| `dangerous-triggers` | `operator-upgrade.yaml`, in `.github/zizmor.yml` | The `workflow_run` jobs act on a successful push run of this repository only and hold a read-only token | the workflow gains a write scope or a job without the conditions |
| `github-env` | `setup-test-deps/action.yaml`, inline | The line appended to `GITHUB_PATH` is the constant `${HOME}/.local/bin` | the step writes another value |

zizmor reads no ignore from `.github/zizmor.yml` for a composite action, so the
`github-env` finding is accepted where it occurs, on the line of the step's
`run: |` followed by the reason. A file-level ignore would also hide a cache added
to a publishing job later, which is why `publish_refs.bats` checks the publishing jobs of
`ci.yaml` and `component-release.yaml` and the local actions they use for one of the
cache-aware actions it names, `actions/cache` and `actions/cache/restore` among
them, and for a `type=gha` build cache. `docker/setup-buildx-action` and
`docker/setup-qemu-action` cache by default and count unless the step's `with:` sets
`cache-binary: false` or `cache-image: false`; `setup-docker-registry` sets
`cache-binary: false`. Release jobs that set up Go disable its cache, and those
that set up Node disable automatic package-manager caching and omit `cache`.

The online audits of zizmor, among them the 15 `ref-version-mismatch` findings on the
version comments, stay off: an offline gate depends on the tree alone, and Renovate
maintains the comments.

## Repository settings

Three settings that no pull request can change carry part of the model, and a
maintainer with an admin token applies them. Each subsection gives the value read
on 2026-12-01, the target, and the commands to apply, read back and roll back the
setting.

### Fork approval

Read on 2026-12-01: `first_time_contributors`. Target: `all_external_contributors`,
so a maintainer approves every run that a pull request of an outside contributor
starts.

Apply:

```bash
gh api -X PUT repos/C5C3/cobaltcore/actions/permissions/fork-pr-contributor-approval \
  -f approval_policy=all_external_contributors
```

Read back, which prints `all_external_contributors`:

```bash
gh api repos/C5C3/cobaltcore/actions/permissions/fork-pr-contributor-approval --jq .approval_policy
```

Roll back:

```bash
gh api -X PUT repos/C5C3/cobaltcore/actions/permissions/fork-pr-contributor-approval \
  -f approval_policy=first_time_contributors
```

The approval covers `pull_request` runs. A `workflow_run` run needs no approval,
which is why `operator-upgrade.yaml` keeps its own conditions.

### Rulesets

Read on 2026-12-01: classic branch protection on `main` with
`allow_force_pushes: true`, `required_approving_review_count: 0` and
`enforce_admins: false`, and no ruleset. No `stable/` branch and no `v*` tag exists
yet. Target: four rulesets. A ruleset has one bypass list for all its rules, so the
rules that hold for everyone and the rules with a bypass are separate rulesets. Role
id 5 is admin, 2 is maintain.

| Name | Target and refs | Rules | Bypass actors |
| --- | --- | --- | --- |
| `protected-branches` | branches `~DEFAULT_BRANCH`, `refs/heads/stable/**` | `deletion`, `non_fast_forward` | none |
| `protected-branches-review` | the same branches | `pull_request`: one approving review, code owner review | admin role, `pull_request` mode |
| `release-tags-create` | tags `refs/tags/v*` | `creation` | admin and maintain roles, `always` |
| `release-tags-immutable` | tags `refs/tags/v*` | `update`, `deletion` | none |

`protected-branches.json`:

```json
{
  "name": "protected-branches",
  "target": "branch",
  "enforcement": "active",
  "bypass_actors": [],
  "conditions": {
    "ref_name": {
      "include": ["~DEFAULT_BRANCH", "refs/heads/stable/**"],
      "exclude": []
    }
  },
  "rules": [
    { "type": "deletion" },
    { "type": "non_fast_forward" }
  ]
}
```

`protected-branches-review.json`:

```json
{
  "name": "protected-branches-review",
  "target": "branch",
  "enforcement": "active",
  "bypass_actors": [
    { "actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "pull_request" }
  ],
  "conditions": {
    "ref_name": {
      "include": ["~DEFAULT_BRANCH", "refs/heads/stable/**"],
      "exclude": []
    }
  },
  "rules": [
    {
      "type": "pull_request",
      "parameters": {
        "required_approving_review_count": 1,
        "require_code_owner_review": true,
        "dismiss_stale_reviews_on_push": false,
        "require_last_push_approval": false,
        "required_review_thread_resolution": false
      }
    }
  ]
}
```

`release-tags-create.json`:

```json
{
  "name": "release-tags-create",
  "target": "tag",
  "enforcement": "active",
  "bypass_actors": [
    { "actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "always" },
    { "actor_id": 2, "actor_type": "RepositoryRole", "bypass_mode": "always" }
  ],
  "conditions": {
    "ref_name": {
      "include": ["refs/tags/v*"],
      "exclude": []
    }
  },
  "rules": [
    { "type": "creation" }
  ]
}
```

`release-tags-immutable.json`:

```json
{
  "name": "release-tags-immutable",
  "target": "tag",
  "enforcement": "active",
  "bypass_actors": [],
  "conditions": {
    "ref_name": {
      "include": ["refs/tags/v*"],
      "exclude": []
    }
  },
  "rules": [
    { "type": "update" },
    { "type": "deletion" }
  ]
}
```

A POST creates a second ruleset of the same name when the first exists, so read the
names back before each apply. Apply each body, `protected-branches-review.json` only
once `.github/CODEOWNERS` is on `main`, because code owner review reads that file:

```bash
gh api repos/C5C3/cobaltcore/rulesets --jq '.[].name'
gh api -X POST repos/C5C3/cobaltcore/rulesets --input protected-branches.json
gh api -X POST repos/C5C3/cobaltcore/rulesets --input release-tags-create.json
gh api -X POST repos/C5C3/cobaltcore/rulesets --input release-tags-immutable.json
gh api -X POST repos/C5C3/cobaltcore/rulesets --input protected-branches-review.json
```

Read back. The first command prints the four names, the second `deletion`,
`non_fast_forward` and `pull_request`:

```bash
gh api repos/C5C3/cobaltcore/rulesets --jq '.[].name'
gh api repos/C5C3/cobaltcore/rules/branches/main --jq '.[].type'
```

Roll back one ruleset by its name. Disabling keeps the body for a later
`enforcement=active`; deleting removes it:

```bash
name=protected-branches-review
id=$(gh api repos/C5C3/cobaltcore/rulesets --jq ".[] | select(.name == \"${name}\") | .id")
gh api -X PUT "repos/C5C3/cobaltcore/rulesets/${id}" -f enforcement=disabled
gh api -X DELETE "repos/C5C3/cobaltcore/rulesets/${id}"
```

The classic protection of `main` stays as it is. A ruleset rule applies beside it,
so its `allow_force_pushes: true` no longer permits a force push. The review rule
changes two things in practice: a Renovate pull request needs one approval before it
merges, and a pull request of the only code owner on a code-owned path merges through
the admin bypass.

### Allowed actions and SHA pinning

Read on 2026-12-01: `allowed_actions: all` and `sha_pinning_required: false`. Target:
the actions GitHub owns, those of verified creators, and every external action in
use, each pinned to a commit SHA.

`selected-actions.json`:

```json
{
  "github_owned_allowed": true,
  "verified_allowed": true,
  "patterns_allowed": [
    "anchore/sbom-action@*",
    "anchore/scan-action@*",
    "azure/setup-helm@*",
    "cachix/cachix-action@*",
    "cachix/install-nix-action@*",
    "codecov/codecov-action@*",
    "docker/metadata-action@*",
    "docker/setup-buildx-action@*",
    "dorny/paths-filter@*",
    "fluxcd/flux2/action@*",
    "golangci/golangci-lint-action@*",
    "helm/kind-action@*",
    "mikefarah/yq@*",
    "sigstore/cosign-installer@*"
  ]
}
```

Each external action has an entry of its own, so the result does not depend on a
creator's verification status. `tests/unit/ci/actions_conventions.bats` fails when a
workflow or a composite action uses an external action that the list above does not
name.

Apply the two commands back to back. The list is accepted only once
`allowed_actions` is `selected`, and a run that starts between the two can fail at
set-up and is re-run:

```bash
gh api -X PUT repos/C5C3/cobaltcore/actions/permissions \
  -F enabled=true -f allowed_actions=selected -F sha_pinning_required=true
gh api -X PUT repos/C5C3/cobaltcore/actions/permissions/selected-actions \
  --input selected-actions.json
```

Read back. The first command prints `selected` and `true`, the second the number of
entries of `patterns_allowed` in `selected-actions.json` above:

```bash
gh api repos/C5C3/cobaltcore/actions/permissions --jq '[.allowed_actions, .sha_pinning_required] | @tsv'
gh api repos/C5C3/cobaltcore/actions/permissions/selected-actions --jq '.patterns_allowed | length'
```

Roll back. The stored list stays and has no effect while `allowed_actions` is `all`:

```bash
gh api -X PUT repos/C5C3/cobaltcore/actions/permissions \
  -F enabled=true -f allowed_actions=all -F sha_pinning_required=false
```

Three points are assumptions until the first pull request run after the change
confirms them: that the sub-path action matches as `fluxcd/flux2/action@*`, that the
`docker://nixos/nix` step of `ci-build-e2e-images.yaml` is not subject to the list,
and that no external composite action uses an action of its own that the list does
not allow. A job that fails at set-up over a disallowed action names it; add its
pattern to the list and to this page, or roll back.

## Approving a fork's run

With the fork approval policy above, a maintainer approves each run that a pull
request of an outside contributor starts. The run uses GitHub-hosted runners only,
and the read-only token of a fork's run, but it still executes the contributor's
code. Before approving, read the diff for:

- changes under `.github/`, to the `Makefile`, under `hack/` or `scripts/`, and to
  `flake.nix`;
- new or changed `go:generate` directives;
- new download URLs, in scripts, Makefiles, Nix expressions and tests.

A change to any of these runs code during the build or the tests that the diff of
the Go sources does not show. The approval covers the `pull_request` runs of the
pull request; `workflow_run` runs never wait for one, so the jobs of
`operator-upgrade.yaml` check the triggering run themselves.

:::
