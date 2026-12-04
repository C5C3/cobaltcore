---
name: prerelease-cobaltcore
description: Use when cutting a CobaltCore distribution candidate from a release branch. Publish pending component versions and verify the generated bundle.
---

# Cut a distribution candidate

Fetch the target repository’s main, series branches and tags. Confirm the
requested series and selected commit. The first series starts at
`release/0.1`; a later `release/X.Y` must include the previous stable
distribution tag in its ancestry. If the series branch does not exist, verify
the chosen starting SHA, then create and publish the branch there when
authorized.

## Select component releases

Read the [release catalog](../../../.github/actions/semantic-release/components.mjs)
at the series commit. The first candidate builds and signs every owned
component at its configured starting version. Entries without an
`initialVersion` start at `0.1.0`. Each operator supplies a chart and
controller image, `target-cluster-access` supplies a chart, and OpenBao uses
upstream pins.

For later candidates, the [component planner](../../../.github/actions/semantic-release/distribution-components.mjs)
uses each component's own history. Multiple features in one component before
a cut give it one minor bump. Shared build inputs can affect several components.
The main-push preview reports pending versions. The candidate publishes new
versions from the series commit and reuses signed digests for the others.

For a fix that landed after branching, backport the original change to the
series with its Conventional Commit subject. For an OpenBao upgrade, update
the deployment's chart version and digest on the series. CI generates the
component lock from the selected versions.

## Publish and validate

Check for an existing published candidate at the selected SHA. If present,
return its URL. Otherwise, when publication is requested, dispatch CI on the
series branch after the changes have landed. For the first series:

```bash
gh workflow run ci.yaml --repo C5C3/cobaltcore --ref release/0.1 -f distribution=candidate
```

The planner analyzes distribution inputs since the preceding release. It
bootstraps at `v0.0.0`, checks the planned series, and skips publication
when there is no qualifying change. For the first series, expect the GitHub
prerelease `v0.1.0-rc.1`. CI verifies the signed pins, renders the selected
charts, and attaches the lock, installation bundle, and verification files.
For an interrupted upload, rerun the failed jobs of the original run.

Record the RC tag and commit. Follow the prerelease’s `COMPONENTS.md` for
prerequisites and target-cluster access, verify `SHA256SUMS`, and exercise
the downloaded `install.yaml` in the validation environment. Record install,
upgrade and compatibility results against that RC. Route a failed validation
to [the series-fix playbook](../cherrypick-into-release/SKILL.md) and an
approved RC to [stable promotion](../promote-release/SKILL.md).
