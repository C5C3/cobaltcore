---
name: cherrypick-into-release
description: Prepare a CobaltCore series PR after failed RC validation by selecting a published component version or backporting a distribution fix.
---

# Fix a release series

Fetch main, the release branches and tags from the target repository. Identify
the affected RC, its failed validation and the intended `release/X.Y` branch.
Resolve a supplied RC tag to its commit and confirm it belongs to that series.
Ask only for selections still missing. Start a topic branch from the fetched
series tip; use a separate worktree if there are pending edits.

## Choose the correction

- **An operator needs a code fix.** Prepare or identify the fix PR against main with a
  Conventional Commit describing its impact. After the maintainers merge
  it, wait for the component workflow
  to publish its stable chart and image and record its component tag. Shared
  inputs may release several operators; select only the versions needed by
  the series. For example, select the newly published Nova version to correct
  an RC whose Nova controller failed validation.
- **A suitable component version already exists.** Select that published
  version directly. This also covers returning to an earlier verified version.
  Follow the [pin capture and verification steps](../prerelease-cobaltcore/SKILL.md#select-component-releases)
  on the topic branch. Review the lock diff for the intended component
  versions, digests and original revisions, and preserve the other pins.
- **Distribution-owned inputs need a fix.** Identify the landed main SHA
  for the installation, lock handling or other distribution change. For a
  merged PR, resolve the actual landed commit. Check for an equivalent
  cherry-pick or open backport first. Apply `git cherry-pick -x <sha>` on
  the topic branch, preserving authorship and the source SHA. For a merge
  commit, establish the mainline parent first. Compare with the source diff
  and exercise the affected input on the series.

For a requested backport PR, check for an existing PR with the same selection
or source SHA and base. Push the topic branch and open the PR in the selected
repository. Include the RC, failure, component version or source commit and
verification results. Use a squash subject such as
`fix(distribution): pin the corrected Nova operator`; for a distribution
cherry-pick, preserve the applicable Conventional Commit and breaking footer.

Return the PR URL and base branch. After it lands, use the
[candidate playbook](../prerelease-cobaltcore/SKILL.md) when another RC is
requested. Validate the resulting combination before stable promotion.
