---
name: bump-korc-pin
description: >-
  Diagnose or update the grouped K-ORC main-line source commit and image
  digest. Verify registry availability, image provenance, API compatibility,
  and Renovate automation without coupling routine image updates to Go/Nix locks.
  Use when the K-ORC legs fail on the pinned image ("Could not read provenance",
  ImagePullBackOff), when the grouped Renovate k-orc update is red or missing,
  or when the pin needs a one-time repair.
---

# K-ORC source and image updates

The Flux source pins a full commit from upstream `main`. The controller is
pinned by digest; `newTag: branch-main` names the build line. Renovate owns
both updates in one `k-orc` group, eligible for automerge after required CI.
There is no age delay for a continuously moving main branch.

The Go API dependency remains managed separately. A controller update does
not need the exact same commit in `go.mod` when its consumed API remains
compatible. Do not couple every source/image refresh to a Go bump or Nix
vendor-hash regeneration: that would require recurring manual work and block
the image-update automation. Actual API incompatibility must fail CI and be
addressed as a code/dependency change.

Upstream builds each main commit twice and pushes one index per tag:
`branch-main` and `commit-<short sha>`. The two indexes carry the same
platform images and differ only in their attestations, so their digests
differ. `branch-main` has no configured expiration, but quay drops the digest
it left in the second the tag moves. A `commit-*` tag expires 28 days after
its push and keeps its index until then.

Renovate therefore pins the commit tag's index. The `korc-commit-image`
custom datasource in `renovate.json` reads quay's tag list, picks the
`commit-*` tag pushed with the current `branch-main` build (within 300
seconds, the one that shares its platform image manifests first) and offers
its digest as the digest of `branch-main`. Without such a tag it offers no
release: Renovate reports a failed lookup on the Dependency Dashboard and
leaves the pin alone. A pin lasts 28 days at most, so Renovate updates must
keep merging. A digest provides reproducibility while retained, not
permanent artifact storage.

Resolve the same digest by hand for a one-time repair:

```bash
docker buildx imagetools inspect \
  quay.io/orc/openstack-resource-controller:commit-<short sha> | grep '^Digest'
```

Keep `newTag: branch-main`. Renovate's rule matches it, and the installer
reads provenance from the digest.

## Diagnose a blocked update

1. Inspect the grouped Renovate PR and current pins:

   ```bash
   bash .claude/skills/bump-korc-pin/scripts/korc-pin-status.sh
   ```

   `--offline` checks local fields and docs. Online checks report retention
   and digest availability. The Go API version is reported separately.

2. Check the source and image references:

   ```bash
   gh api repos/k-orc/openstack-resource-controller/commits/main --jq .sha
   docker buildx imagetools inspect quay.io/orc/openstack-resource-controller:commit-<short sha>
   ```

   Main can advance before its image finishes publishing. The installer
   inspects the **pinned digest's** BuildKit provenance and requires every
   platform's VCS revision to match the source commit before any Kubernetes
   write. A partial update stays red until both pins have caught up.

3. If a one-time repair is needed, update the two immutable pins together:

   - `deploy/bases/operators/sources/k-orc.yaml`: full `ref.commit`.
   - `deploy/bases/operators/releases/k-orc.yaml`: `newTag: branch-main` and
     `digest: sha256:<64 hex>`, the index of the commit's `commit-<short sha>`
     tag.

   Read upstream changes under `api/` and `config/`, especially the Keystone
   kinds c5c3 consumes. Existing optional-field additions do not automatically
   require updating the Go API module. If consumed APIs change, follow
   [[check-go-workspace-deps]] and the repository's Nix-lock workflow in that
   explicitly scoped compatibility fix.

4. Verify:

   ```bash
   bin/bats tests/unit/hack/ci_deploy_korc_commit_pin.bats
   bin/bats tests/unit/hack/ci_deploy_korc_main_image.bats
   bin/bats tests/unit/deploy/korc_pin_lockstep.bats
   bin/bats tests/unit/deploy/korc_flux_source.bats
   bin/bats tests/unit/deploy/kind_base_korc_suspend.bats
   bin/bats tests/unit/renovate/korc_source_custommanager.bats
   make test-operator OPERATOR=c5c3
   ```

   Follow [[check-renovate-coverage]] for update-rule changes. Use a disposable
   kind cluster and isolated kubeconfig for `hack/ci-deploy-korc.sh`. It needs
   Docker Buildx and jq for the provenance check; the CI jobs provision Buildx.
   Confirm the controller is Available and watches every namespace. Verify
   the Flux bootstrap path for manifest changes, then remove test clusters.
   Run integration tests when changing the consumed API or Go dependency.

5. Record the source, image digest, compatibility review and tests in the PR
   and [pin-history.md](references/pin-history.md). Reference docs link to the
   manifest instead of duplicating a commit Renovate would leave stale.
   Follow the repository's fork and commit rules. Routine future updates
   belong to Renovate, not a manual pin-maintenance process.
