---
name: cherrypick-into-release
description: Prepare a CobaltCore series PR after failed RC validation by backporting a component or installation fix.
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
  it, backport the landed fix to the series with its original Conventional
  Commit subject. The next candidate publishes the affected components or
  reuses an existing version with matching inputs. Unchanged components
  retain their signed digests.
- **Installation inputs need a fix.** Identify the landed main SHA for the
  installation manifests, workload source refs or bundle generator. For a
  merged PR, resolve the actual landed commit. Check for an equivalent
  cherry-pick or open backport first. Apply `git cherry-pick -x <sha>` on
  the topic branch, preserving authorship and the source SHA. For a merge
  commit, establish the mainline parent first. Compare with the source diff
  and exercise the affected input on the series.

For a requested backport PR, check for an existing PR with the same source SHA
and base. Push the topic branch and open the PR in the selected
repository. Include the RC, failure, component version or source commit and
verification results. Describe the shipped fix in the squash subject, for
example `fix(nova): correct instance scheduling`. For a cherry-pick, preserve
the applicable Conventional Commit and breaking footer.

Return the PR URL and base branch. After it lands, use the
[candidate playbook](../prerelease-cobaltcore/SKILL.md) when another RC is
requested. Validate the resulting combination before stable promotion.
