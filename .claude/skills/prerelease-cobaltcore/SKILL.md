---
name: prerelease-cobaltcore
description: Select published components for a CobaltCore distribution and cut a release candidate from its reviewed series branch.
---

# Cut a distribution candidate

Fetch the target repository’s main, series branches and tags. Confirm the
requested series and selected commit. The first series starts at
`release/0.1`; a later `release/X.Y` must include the previous stable
distribution tag in its ancestry. If the series branch does not exist, verify
the chosen starting SHA, then create and publish the branch there when
authorized. Base the pin PR on that series.

## Select component releases

The [release catalog](../../../.github/actions/semantic-release/components.json)
lists the components published from main and the starting version for each.
A new component qualifies for its first release through changes in its own
directory. Once a component has a `<name>-vX.Y.Z` tag, the
[component planner](../../../.github/actions/semantic-release/components.mjs)
selects commits that changed the operator module, shared Go or Helm code,
shared Nix image inputs, or an imported sibling’s API or module files. The
same selection drives its version and notes. A fix or performance change
bumps patch, a feature bumps minor, and a breaking change bumps major. For
example, a fix confined to Nova’s controller can release Nova alone. A
change to Nova’s API can also release its consumer, the control-plane operator.

Each owned operator supplies a chart and image at its component version.
`target-cluster-access` supplies a chart only. Upstream dependencies such as
OpenBao keep their publisher’s version and signing identity.

On a topic branch based on the selected series, choose the published version.
For example, with `NOVA_VERSION` set to an existing stable Nova release:

```bash
python3 hack/ci-distribution-assets.py capture --component nova-operator --version "$NOVA_VERSION"
git diff -- distribution/components.lock.json
python3 hack/ci-distribution-assets.py verify
```

Review the full repositories, immutable digests and original source revisions.
Confirm the other pins stayed fixed. For OpenBao, update its deployment
source pin before capture. Open the requested series PR with a Conventional Commit describing its
distribution impact, such as `fix(distribution): select the Nova scheduling
fix`. For a preparation request, return the PR for review. Candidate
publication uses the series SHA after maintainers merge the selection.

## Publish and validate

Check for an existing published candidate at the selected SHA. If present,
return its URL. Otherwise, when publication is requested, dispatch CI on the
series branch after the selection has landed. For the first series:

```bash
gh workflow run ci.yaml --ref release/0.1 -f distribution=candidate
```

The planner analyzes distribution inputs since the preceding release. It
bootstraps at `v0.0.0`, checks the planned series, and skips publication
when there is no qualifying change. CI verifies the signed pins, renders the
selected charts and attaches the installation inventory to the prerelease.
For an interrupted upload, rerun the failed jobs of the original run.

Record the RC tag and commit. Follow the prerelease’s `COMPONENTS.md` for
prerequisites and target-cluster access, verify `SHA256SUMS`, and exercise
the downloaded `install.yaml` in the validation environment. Record install,
upgrade and compatibility results against that RC. Route a failed validation
to [the series-fix playbook](../cherrypick-into-release/SKILL.md) and an
approved RC to [stable promotion](../promote-release/SKILL.md).
