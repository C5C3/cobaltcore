---
name: promote-release
description: Promote the highest validated CobaltCore distribution RC at its approved commit and verify the stable release against its exact candidate assets.
---

# Promote an approved distribution candidate

Fetch the target repository’s distribution tags and branch tips. Identify
the highest numeric `vX.Y.Z-rc.N` for the requested stable version. Confirm
its GitHub prerelease is published and its tag resolves to the SHA in the
approved install and upgrade evidence. If validation failed or a higher RC
exists, use the [series-fix playbook](../cherrypick-into-release/SKILL.md)
or obtain validation for the newer candidate.

When stable publication is requested, dispatch CI from a branch pointing
at exactly the approved SHA. Use `release/X.Y` if it still points there.
For example:

```bash
gh workflow run ci.yaml --ref release/0.1 -f distribution=stable
```

If the series advanced, use `promote/X.Y` at the approved SHA. Verify the
remote ref before dispatch and obtain authorization to publish that branch
if needed. The planner must produce the stable tag obtained by removing
the RC suffix. CI checks the highest RC, its source commit, release asset
digests and checksums, the generated candidate lock and the signed component pins.

After publication, confirm the stable tag resolves to the approved commit
and the GitHub Release links to the tested RC. Compare the six asset names
and digests, for example with `RC_TAG` and `STABLE_TAG` set:

```bash
for tag in "$RC_TAG" "$STABLE_TAG"; do
  gh release view "$tag" --json assets --jq '.assets | sort_by(.name)[] | [.name, .digest] | @tsv' > "$tag.assets"
done
diff -u "$RC_TAG.assets" "$STABLE_TAG.assets"
```

The lock, manifest, installation inventory, component list, release notes
and checksums must be byte-identical. Each selected component retains its
version, digest and original source revision. For an interrupted upload,
rerun the failed jobs of the original run to reuse its saved plan. Return
the stable release URL together with the verified RC tag and SHA.
