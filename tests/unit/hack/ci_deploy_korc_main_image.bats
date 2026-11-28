#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# A grouped Renovate update may race an upstream image build. The immutable
# image's provenance must match every platform before any Kubernetes API write.
#
# Usage: bin/bats tests/unit/hack/ci_deploy_korc_main_image.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

# The bodies below are not indented: indented, git takes this file for a new
# one and loses its history (21 percent similarity, a rename needs 50).
commit="0123456789abcdef0123456789abcdef01234567"
digest="sha256:$(printf 'a%.0s' {1..64})"

setup() {
tmp="$BATS_TEST_TMPDIR"
cat >"$tmp/source.yaml" <<EOF
spec:
  ref:
    commit: ${commit}
EOF
cat >"$tmp/release.yaml" <<EOF
spec:
  images:
    - name: controller
      newTag: branch-main
      digest: ${digest}
EOF
jq -n --arg commit "$commit" '{"linux/amd64":{SLSA:{runDetails:{metadata:{buildkit_metadata:{vcs:{revision:$commit}}}}}},"linux/arm64":{SLSA:{runDetails:{metadata:{buildkit_metadata:{vcs:{revision:$commit}}}}}}}' >"$tmp/provenance.json"

stub_script git <<'SH'
if [ "$1" = clone ]; then
  for destination in "$@"; do :; done
  mkdir -p "$destination"
fi
SH
stub_on kubectl '*'
stub_script docker <<'SH'
[ "${TEST_DOCKER_FAIL:-false}" != true ] || exit 1
cat "$TEST_PROVENANCE"
SH
}

run_pin() {
  stub_calls_clear
  with_stubs env TEST_PROVENANCE="$tmp/provenance.json" \
    KORC_VERIFY_ONLY="${1:-false}" \
    KORC_SOURCE="$tmp/source.yaml" KORC_RELEASE="$tmp/release.yaml" \
    bash "$PROJECT_ROOT/hack/ci-deploy-korc.sh" 2>&1
}

@test "matching provenance on every platform deploys" {
run run_pin
assert_eq "matching provenance on every platform deploys" 0 "$status"
assert_contains "the installer applies the pinned base" "$(stub_calls kubectl)" 'apply --server-side -k'
assert_contains "provenance is inspected by immutable digest" "$(stub_calls docker)" "quay.io/orc/openstack-resource-controller@${digest}"
assert_not_contains "provenance does not query the moving tag" "$(stub_calls docker)" ':branch-main'
}

@test "a source-only Renovate bump fails provenance verification" {
sed "s/${commit}/${commit%?}8/" "$tmp/source.yaml" >"$tmp/source-bump.yaml"
cp "$tmp/source.yaml" "$tmp/source-original.yaml"
mv "$tmp/source-bump.yaml" "$tmp/source.yaml"
run run_pin
assert_nonzero_exit "a source-only Renovate bump fails provenance verification" "$status"
assert_eq "a source-only bump causes no Kubernetes API calls" '' "$(stub_calls kubectl)"
mv "$tmp/source-original.yaml" "$tmp/source.yaml"
}

@test "one mismatched platform blocks deployment" {
jq '."linux/arm64".SLSA.runDetails.metadata.buildkit_metadata.vcs.revision = "other-commit"' "$tmp/provenance.json" >"$tmp/bad.json"
mv "$tmp/bad.json" "$tmp/provenance.json"
run run_pin
assert_nonzero_exit "one mismatched platform blocks deployment" "$status"
assert_contains "the failure identifies source/image drift" "$output" 'image provenance does not match the pinned commit'
assert_eq "a mismatch causes no Kubernetes API calls" '' "$(stub_calls kubectl)"
}

@test "absent or malformed provenance fails closed" {
for json in '{}' 'null' '{"linux/amd64":{}}' 'invalid-json'; do
  printf '%s\n' "$json" >"$tmp/provenance.json"
  run run_pin
  soft assert_nonzero_exit "absent or malformed provenance fails closed: $json" "$status"
  assert_eq "absent provenance causes no Kubernetes API calls" '' "$(stub_calls kubectl)"
done
}

@test "registry inspection failure blocks deployment" {
printf '%s\n' 'invalid-json' >"$tmp/provenance.json"
TEST_DOCKER_FAIL=true run run_pin
assert_nonzero_exit "registry inspection failure blocks deployment" "$status"
assert_eq "registry failure causes no Kubernetes API calls" '' "$(stub_calls kubectl)"
}

@test "verify-only checks local pins offline" {
printf '%s\n' 'invalid-json' >"$tmp/provenance.json"
run run_pin true
assert_eq "verify-only checks local pins offline" 0 "$status"
assert_eq "verify-only never inspects the registry" '' "$(stub_calls docker)"
}
