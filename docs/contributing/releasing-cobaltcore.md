---
title: Releasing CobaltCore
---

<!--
SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
SPDX-License-Identifier: Apache-2.0
-->

# Releasing CobaltCore

Each operator has its own version. A CobaltCore distribution has a separate
version and records the exact charts and images that were tested together.

## What to put in your PR

Use a Conventional Commit subject for the commit that lands. If you squash the
PR, check the final squash subject and preserve any breaking-change footer.
The files changed determine which components are affected. The commit type
determines the size of the bump once a component has a published version.

| Change | Example subject | Release effect |
| --- | --- | --- |
| Fix in the Keystone operator | `fix(keycloak): correct federation login` | A pending Keystone patch. The distribution counts the fix when the series branch includes it. |
| Feature in the Nova controller | `feat(nova): support a new scheduling option` | A pending Nova minor. Two features before the same candidate share one minor bump. |
| Breaking API change | `feat(nova)!: remove the old scheduling field` | A pending major for each already published component that consumes the changed API. Explain the migration in the commit body. |
| Workflow-only fix | `fix(ci): retry a failed upload` | No component or distribution bump. |

Look at **Pending component versions** in the Component releases workflow
summary after a push to `main`. CI generates the distribution lock when a
maintainer cuts a candidate. New components start at `0.1.0` by default.
[Component registration and release inputs](../reference/ci-cd/ci-workflow.md#component-releases-at-candidate-cut)

## Cut and test a candidate

1. Create `release/0.1` at the reviewed `main` commit for the first
   distribution. For a later series, choose a commit that includes the
   preceding stable distribution tag.
2. In the C5C3/cobaltcore repository under **Actions → CI → Run workflow**, select the series branch and choose
   `candidate`. The equivalent command is
   `gh workflow run ci.yaml --repo C5C3/cobaltcore --ref release/0.1 -f distribution=candidate`.
3. Open the resulting GitHub prerelease, initially `v0.1.0-rc.1`. The first
   candidate publishes fresh signed charts for all 11 owned components and
   controller images for the ten operators. Later candidates publish new
   component versions as needed and reuse the digests of the others.
4. Download the candidate assets into an empty directory. Run
   `sha256sum -c SHA256SUMS`, follow the prerequisites in `COMPONENTS.md`,
   and test installation and upgrade with that candidate's `install.yaml`.
   Record the RC tag, source commit, and test results.

For a validation failure, merge the correction on `main` and backport the
landed commit to the series through a PR. Preserve its Conventional Commit
subject. Once the fix lands, dispatch `candidate` again and test the new RC.
For an interrupted upload, rerun the failed jobs of the original Actions run
to reuse its saved plan.

## Promote the tested candidate

When the highest RC for the target version passes validation, select
`stable` on the same release branch and enter the tested tag in
`candidate_tag`. For example, to promote the first candidate:

```bash
gh workflow run ci.yaml --repo C5C3/cobaltcore --ref release/0.1 \
  -f distribution=stable -f candidate_tag=v0.1.0-rc.1
```

CI tags the candidate's commit as stable even if a backport has since
landed on the branch. If a newer RC exists for that version, test it
and dispatch with its tag.

The stable GitHub Release, initially `v0.1.0`, links to the approved RC and
reuses all six files byte for byte. The component versions and digests stay
the same. [Bundle contents and promotion checks](../reference/ci-cd/ci-workflow.md#github-release)

The repository also provides skills for cutting, backporting, and promoting
a release in Claude Code or Codex. [Release skills](./claude-skills.md#how-to-invoke-a-skill)
