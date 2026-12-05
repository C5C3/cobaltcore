---
name: promote-release
description: Use when promoting a validated CobaltCore distribution candidate to stable. Check the highest RC at the approved commit and verify identical assets.
---

# Promote an approved distribution candidate

Fetch the target repository’s distribution tags and branch tips. Identify
the highest numeric `vX.Y.Z-rc.N` for the requested stable version. Confirm
its GitHub prerelease is published and its tag resolves to the SHA in the
approved install and upgrade evidence. If a higher RC exists, obtain
validation for that RC before promotion. If validation failed, use the
[series-fix playbook](../cherrypick-into-release/SKILL.md).

When stable publication is requested, dispatch CI on the release series and
pass the approved RC tag. For example, to promote the first candidate:

```bash
gh workflow run ci.yaml --repo C5C3/cobaltcore --ref release/0.1 \
  -f distribution=stable -f candidate_tag=v0.1.0-rc.1
```

The series may contain later commits. CI checks the RC belongs to the series,
checks out its exact commit and verifies it is the highest RC for the stable
version. It verifies the asset digests, checksums, lock and signed component
pins before tagging that commit as stable.

After publication, confirm the stable tag resolves to the approved commit
and the GitHub Release links to the tested RC. Compare the six asset names
and digests, for example with `RC_TAG` and `STABLE_TAG` set:

```bash
for tag in "$RC_TAG" "$STABLE_TAG"; do
  gh release view "$tag" --repo C5C3/cobaltcore --json assets --jq '.assets | sort_by(.name)[] | [.name, .digest] | @tsv' > "$tag.assets"
done
diff -u "$RC_TAG.assets" "$STABLE_TAG.assets"
```

Expect `components.lock.json`, `release-manifest.json`, `install.yaml`,
`COMPONENTS.md`, `RELEASE_NOTES.md`, and `SHA256SUMS` from the RC,
each with the same digest. Each selected component retains its
version, digest and original source revision. For an interrupted upload,
rerun the failed jobs of the original run to reuse its saved plan. Return
the stable release URL together with the verified RC tag and SHA.
