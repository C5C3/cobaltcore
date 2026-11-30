#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify inventory-release-touchpoints.sh of the prepare-new-release skill:
# its three errors, the inventory of a complete release and of one that does
# not exist yet, and how it reads service patches, constraint overrides, the
# upgrade path, the per-release e2e variants and the release floor.
#
# The script cds to the directory four levels above itself, so each test runs
# a copy in a tree of its own. setup_file builds the tree once and setup
# copies it: release 2026.1 with the service keystone, every touch point done.
# A test changes what its case is about, and most ask for 2026.2, which the
# tree does not hold. A case compares the whole section it targets. The script
# is an inventory, so it exits 0 for an open touch point too.
#
# The decision points other than the release floor are left out: the script
# prints them for a reader and draws no verdict from them. The tree lacks most
# of their files, which the script's grep and sed report on stderr, so the
# tests keep stderr apart. Needs no tool beyond the ones every test uses.
#
# Usage: bin/bats tests/unit/ci/prepare_new_release_inventory.bats

load '../../lib/bats/common'

SCRIPT=".claude/skills/prepare-new-release/scripts/inventory-release-touchpoints.sh"
API="operators/keystone/api/v1alpha1"
FLOOR="internal/common/release/release.go"
TEMPEST="tests/tempest/keystone-2026-1"
INFRA_DOC="docs/reference/testing/tempest-test-infrastructure.md"

setup_file() {
  local tree="$BATS_FILE_TMPDIR/tree"
  mkdir -p "$tree/$(dirname "$SCRIPT")" "$tree/releases/2026.1/test-excludes" \
    "$tree/overrides/2026.1" "$tree/patches/keystone/2026.1" "$tree/$API/catalogs" \
    "$tree/hack" "$tree/$TEMPEST" "$tree/$(dirname "$INFRA_DOC")" \
    "$tree/tests/e2e/keystone/basic-deployment" "$tree/$(dirname "$FLOOR")"
  cp "$PROJECT_ROOT/$SCRIPT" "$tree/$SCRIPT"
  cd "$tree"
  echo 'keystone: "29.0.0"' >releases/2026.1/source-refs.yaml
  echo 'tempest: "46.3.0"' >releases/2026.1/test-refs.yaml
  echo 'keystone===29.0.0' >releases/2026.1/upper-constraints.txt
  touch releases/2026.1/extra-packages.yaml releases/2026.1/test-excludes/keystone.txt \
    "$API/catalogs/2026.1.json" "$TEMPEST/exclude-tests.txt" "$TEMPEST/include-tests.txt" \
    "$TEMPEST/tempest.conf"
  printf '%s\n' '-keystone' 'lhafile===0.3.1' >overrides/2026.1/constraints.txt
  echo 'Subject: Fix the login' >patches/keystone/2026.1/0001-fix-login.patch
  echo 'Expect(catalogs).To(HaveKey("2026.1")); releases := []string{"2026.1"}' \
    >"$API/option_catalog_test.go"
  echo 'ALL_TEMPEST_SERVICES=(keystone)' >hack/ci-generate-tempest-matrix.sh
  echo "image: ghcr.io/c5c3/tempest:2026.1" >"$TEMPEST/00-tempest.yaml"
  echo "- \`$TEMPEST/\`" >"$INFRA_DOC"
  echo '  tag: "2026.1"' >tests/e2e/keystone/basic-deployment/00-keystone-cr.yaml
  echo 'var MinimumSupported = Release{Year: 2026, Minor: 1, Raw: "2026.1"}' >"$FLOOR"
  echo 'The releases are: 2026.1' >README.md
}

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  cp -R "$BATS_FILE_TMPDIR/tree" "$TREE"
  cd "$TREE"
}

# inventory [<argument>...]: runs the staged script with stderr in $stderr.
inventory() {
  run --separate-stderr bash "$TREE/$SCRIPT" "$@"
}

# section <start>: the lines below the header of the last run that starts
# with "== <start>", up to the next empty line.
section() {
  awk -v header="== $1" 'index($0, header) == 1 { f = 1; next } $0 == "" { f = 0 } f' <<<"$output"
}

# marked <mark>: the lines of the last run that start with [<mark>].
marked() {
  grep "^  \[$1\]" <<<"$output" || true
}

# write_pin <file> <field> <value>: a manifest with that one field.
write_pin() {
  mkdir -p "$(dirname "$1")"
  echo "  $2: \"$3\"" >"$1"
}

check_usage() {
  inventory "$@"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "stderr holds the usage line" \
    "usage: $TREE/$SCRIPT [<version>]   (YYYY.N with N in {1,2}, e.g. 2026.2)" "$stderr"
  assert_eq "nothing is inventoried" "" "$output"
}
bats_test_function --description "two arguments exit 2 with the usage line" -- \
  check_usage 2026.1 2026.2
bats_test_function --description "2026.3 exits 2 with the usage line" -- \
  check_usage 2026.3

@test "a tree whose source-refs.yaml files name no service exits 1" {
  echo '# no service yet' >releases/2026.1/source-refs.yaml
  inventory
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "stderr says what is missing" \
    "error: no service keys in releases/*/source-refs.yaml — nothing to inventory" "$stderr"
  assert_eq "nothing is inventoried" "" "$output"
}

@test "a matrix generator without an ALL_TEMPEST_SERVICES array exits 1" {
  echo 'ALL_TEMPEST_SERVICES="keystone"' >hack/ci-generate-tempest-matrix.sh
  inventory
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "stderr names the generator" \
    "error: could not parse ALL_TEMPEST_SERVICES from hack/ci-generate-tempest-matrix.sh — the declaration changed shape; update this inventory" \
    "$stderr"
  assert_eq "nothing is inventoried" "" "$output"
}

@test "a complete release leaves no touch point open" {
  inventory
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "without an argument it takes the release of the tree" "$output" \
    "########## release 2026.1 ##########"
  assert_eq "the summary counts every touch point as done" \
    "Summary: 18 done, 0 todo (inventory only — todo is expected for a release being added)" \
    "${lines[${#lines[@]} - 1]}"
  assert_eq "no touch point is open" "" "$(marked TODO)"
}

@test "a new version prints a [TODO] line for each touch point" {
  inventory 2026.2
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "it takes the release of its argument" "$output" \
    "########## release 2026.2 ##########"
  assert_eq "every touch point of 2026.2 is open" \
    "  [TODO] releases/2026.2/source-refs.yaml (activates build/test matrices)
  [TODO] releases/2026.2/test-refs.yaml (tempest + plugin PyPI pins)
  [TODO] releases/2026.2/test-refs.yaml pins tempest (as releases/2026.1/ does)
  [TODO] releases/2026.2/extra-packages.yaml (per-service pip/apt extras)
  [TODO] releases/2026.2/upper-constraints.txt (upstream constraints snapshot)
  [TODO] releases/2026.2/test-excludes/keystone.txt (carry over, re-triage per series)
  [TODO] $API/catalogs/2026.2.json
  [TODO] $API/option_catalog_test.go asserts HaveKey(\"2026.2\")
  [TODO] patches/keystone/2026.2/ (2026.1 carries 1 patch(es); each has a 2026.2 twin or says \"No 2026.2 twin\")
  [TODO] overrides/2026.2/constraints.txt strips the keystone pin releases/2026.1/upper-constraints.txt carries (-keystone, scripts/apply-constraint-overrides.sh)
  [TODO] overrides/2026.2/constraints.txt pins lhafile (as overrides/2026.1/constraints.txt does)
  [TODO] tests/tempest/keystone-2026-2/ directory
  [TODO] tests/tempest/keystone-2026-2/exclude-tests.txt
  [TODO] tests/tempest/keystone-2026-2/include-tests.txt
  [TODO] tests/tempest/keystone-2026-2/tempest.conf
  [TODO] tests/tempest/keystone-2026-2/ CR fixtures pin \"2026.2\" everywhere (tags, openStackRelease, image refs)
  [TODO] $INFRA_DOC lists tests/tempest/keystone-2026-2/
  [TODO] tests/e2e/keystone/basic-deployment-2026-2/ variant (chainsaw-test.yaml)
  [TODO] tests/e2e/keystone/basic-deployment-2026-2/ pins \"2026.2\" everywhere (tempest client image exempt)
  [TODO] README.md names 2026.2
  [TODO] every one-line []string release list in *_test.go names 2026.2" \
    "$(marked TODO)"
  assert_eq "the summary counts them" \
    "Summary: 0 done, 21 todo (inventory only — todo is expected for a release being added)" \
    "${lines[${#lines[@]} - 1]}"
}

# check_patches <verdict> <number of patches of 2026.1>: 2026.2 exists, so the
# patches it takes over are not those of the newest release.
check_patches() {
  mkdir releases/2026.2
  inventory 2026.2
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the line of keystone is [$1]" \
    "  [$1] patches/keystone/2026.2/ (2026.1 carries $2 patch(es); each has a 2026.2 twin or says \"No 2026.2 twin\")" \
    "$(section 'Service patches')"
}

@test "a patch with a twin under another number is done" {
  mkdir patches/keystone/2026.2
  touch patches/keystone/2026.2/0007-fix-login.patch
  check_patches DONE 1
}

@test "a patch whose header says that it has no twin is done" {
  echo 'No 2026.2 twin: fixed upstream.' >>patches/keystone/2026.1/0001-fix-login.patch
  check_patches DONE 1
}

@test "a patch with neither a twin nor that header is open, also beside one with a twin" {
  mkdir patches/keystone/2026.2
  touch patches/keystone/2026.2/0001-fix-login.patch
  echo 'No 2027.1 twin: fixed upstream.' >patches/keystone/2026.1/0002-fix-cache.patch
  check_patches TODO 2
}

@test "an override file with the strip line and every earlier pin is done" {
  mkdir overrides/2026.2
  printf '%s\n' '-keystone' 'lhafile===0.4.0' >overrides/2026.2/constraints.txt
  inventory 2026.2
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "both lines are done" \
    "  [DONE] overrides/2026.2/constraints.txt strips the keystone pin releases/2026.1/upper-constraints.txt carries (-keystone, scripts/apply-constraint-overrides.sh)
  [DONE] overrides/2026.2/constraints.txt pins lhafile (as overrides/2026.1/constraints.txt does)" \
    "$(section 'Constraint overrides')"
}

@test "an override file with other packages only is open" {
  mkdir overrides/2026.2
  printf '%s\n' '-keystonemiddleware' 'python-lhafile===0.4.0' >overrides/2026.2/constraints.txt
  inventory 2026.2
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "both lines are open" \
    "  [TODO] overrides/2026.2/constraints.txt strips the keystone pin releases/2026.1/upper-constraints.txt carries (-keystone, scripts/apply-constraint-overrides.sh)
  [TODO] overrides/2026.2/constraints.txt pins lhafile (as overrides/2026.1/constraints.txt does)" \
    "$(section 'Constraint overrides')"
}

@test "a release whose own constraints pin no service needs no strip line" {
  mkdir releases/2026.2
  mv releases/2026.1/upper-constraints.txt releases/2026.2/
  echo 'keystonemiddleware===12.0.0' >releases/2026.1/upper-constraints.txt
  inventory 2026.1
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "a note takes the place of the line, whatever the newest release pins" \
    "  [INFO] no service is pinned in releases/2026.1/upper-constraints.txt — no strip line needed" \
    "$(section 'Constraint overrides')"
}

# stage_upgrade_suites: the suites of the transition 2026.1 -> 2026.2. The
# abort suite of glance pulls from a registry that never resolves, the one of
# keystone relies on a release nobody built.
stage_upgrade_suites() {
  local suite
  for suite in release-upgrade upgrade-flow; do
    write_pin "tests/e2e/keystone/$suite/00-keystone-cr.yaml" tag 2026.1
    write_pin "tests/e2e/keystone/$suite/01-patch-upgrade.yaml" tag 2026.2
  done
  write_pin tests/e2e/keystone/upgrade-flow/02-patch-skip-level.yaml tag 2027.2
  write_pin tests/e2e/c5c3/hop/00-controlplane-cr.yaml openStackRelease 2026.1
  write_pin tests/e2e/c5c3/hop/01-patch-upgrade.yaml openStackRelease 2026.2
  write_pin tests/e2e/glance/upgrade-abort/00-glance-cr.yaml tag 2026.1
  write_pin tests/e2e/glance/upgrade-abort/01-patch-stuck-upgrade.yaml tag 2026.2
  echo '  repository: registry.invalid/glance' \
    >>tests/e2e/glance/upgrade-abort/01-patch-stuck-upgrade.yaml
  write_pin tests/e2e/keystone/upgrade-abort/00-keystone-cr.yaml tag 2026.2
  write_pin tests/e2e/keystone/upgrade-abort/01-patch-stuck-upgrade.yaml tag 2027.1
}

@test "upgrade suites of the newest transition are done" {
  stage_upgrade_suites
  inventory 2026.2
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "every suite is done" \
    "  [DONE] tests/e2e/keystone/release-upgrade tests 2026.1 -> 2026.2 (now 2026.1 -> 2026.2)
  [DONE] tests/e2e/keystone/upgrade-flow tests 2026.1 -> 2026.2 (now 2026.1 -> 2026.2)
  [DONE] tests/e2e/c5c3/hop tests 2026.1 -> 2026.2 (now 2026.1 -> 2026.2)
  [DONE] tests/e2e/keystone/upgrade-flow/02-patch-skip-level.yaml targets a release neither wired nor sequential from 2026.2 (now 2027.2)
  [DONE] tests/e2e/glance/upgrade-abort starts at a wired release and wedges on its successor via registry.invalid (now 2026.1 -> 2026.2)
  [DONE] tests/e2e/keystone/upgrade-abort wedges 2026.2 -> 2027.1 on a target the e2e leg loads no image for (now 2026.2 -> 2027.1)" \
    "$(section 'Upgrade path')"
}

@test "upgrade suites of any other transition are open" {
  stage_upgrade_suites
  mkdir releases/2026.2
  # One wrong release makes a pair stale, so only the hop has two. The glance
  # suite skips a release. The three skip-level targets are the successor, a
  # wired release and the release itself.
  write_pin tests/e2e/keystone/release-upgrade/00-keystone-cr.yaml tag 2026.2
  write_pin tests/e2e/keystone/upgrade-flow/01-patch-upgrade.yaml tag 2027.1
  write_pin tests/e2e/keystone/upgrade-flow/03-patch-skip-level.yaml tag 2026.1
  write_pin tests/e2e/keystone/upgrade-flow/04-patch-skip-level.yaml tag 2027.1
  write_pin tests/e2e/glance/upgrade-abort/00-glance-cr.yaml tag 2025.2
  write_pin tests/e2e/keystone/upgrade-abort/01-patch-stuck-upgrade.yaml tag 2027.2
  write_pin tests/e2e/nova/upgrade-abort/00-nova-cr.yaml tag 2027.1
  write_pin tests/e2e/nova/upgrade-abort/01-patch-stuck-upgrade.yaml tag 2028.1
  inventory 2027.1
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "every suite is open" \
    "  [TODO] tests/e2e/keystone/release-upgrade tests 2026.2 -> 2027.1 (now 2026.2 -> 2026.2)
  [TODO] tests/e2e/keystone/upgrade-flow tests 2026.2 -> 2027.1 (now 2026.1 -> 2027.1)
  [TODO] tests/e2e/c5c3/hop tests 2026.2 -> 2027.1 (now 2026.1 -> 2026.2)
  [TODO] tests/e2e/keystone/upgrade-flow/02-patch-skip-level.yaml targets a release neither wired nor sequential from 2027.1 (now 2027.2)
  [TODO] tests/e2e/keystone/upgrade-flow/03-patch-skip-level.yaml targets a release neither wired nor sequential from 2027.1 (now 2026.1)
  [TODO] tests/e2e/keystone/upgrade-flow/04-patch-skip-level.yaml targets a release neither wired nor sequential from 2027.1 (now 2027.1)
  [TODO] tests/e2e/glance/upgrade-abort starts at a wired release and wedges on its successor via registry.invalid (now 2025.2 -> 2026.2)
  [TODO] tests/e2e/keystone/upgrade-abort wedges 2027.1 -> 2027.2 on a target the e2e leg loads no image for (now 2026.2 -> 2027.2)
  [TODO] tests/e2e/nova/upgrade-abort wedges 2027.1 -> 2027.2 on a target the e2e leg loads no image for (now 2027.1 -> 2028.1)" \
    "$(section 'Upgrade path')"
}

VARIANT="tests/e2e/keystone/basic-deployment-2026-2"

# stage_variant <tag>: the 2026.2 variant with a CR at 2026.2, a second one at
# <tag>, the tempest client image of 2026.1, and a comment with a 2026.1 tag.
stage_variant() {
  write_pin "$VARIANT/00-keystone-cr.yaml" tag 2026.2
  write_pin "$VARIANT/01-keystone-patch.yaml" tag "$1"
  printf '# tag: "2026.1"\nimage: ghcr.io/c5c3/tempest:2026.1\n' >"$VARIANT/02-tempest-job.yaml"
  touch "$VARIANT/chainsaw-test.yaml"
}

@test "a variant that pins its release is done, whatever the tempest client image" {
  stage_variant 2026.2
  inventory 2026.2
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "both lines are done" \
    "  [DONE] $VARIANT/ variant (chainsaw-test.yaml)
  [DONE] $VARIANT/ pins \"2026.2\" everywhere (tempest client image exempt)" \
    "$(section 'Per-release e2e coverage')"
}

@test "a variant that still pins another release is open" {
  stage_variant 2026.1
  inventory 2026.2
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the variant is there, its pins are open" \
    "  [DONE] $VARIANT/ variant (chainsaw-test.yaml)
  [TODO] $VARIANT/ pins \"2026.2\" everywhere (tempest client image exempt)" \
    "$(section 'Per-release e2e coverage')"
}

@test "a variant with the tempest client image alone is open" {
  mkdir "$VARIANT"
  echo 'image: ghcr.io/c5c3/tempest:2026.2' >"$VARIANT/02-tempest-job.yaml"
  inventory 2026.2
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the suite and the pins are open" \
    "  [TODO] $VARIANT/ variant (chainsaw-test.yaml)
  [TODO] $VARIANT/ pins \"2026.2\" everywhere (tempest client image exempt)" \
    "$(section 'Per-release e2e coverage')"
}

@test "the release of the plain basic-deployment suite needs no variant" {
  inventory 2026.1
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the plain suite covers it" \
    "  [DONE] keystone: covered by the plain basic-deployment suite (tag \"2026.1\")" \
    "$(section 'Per-release e2e coverage')"
}

@test "the release floor is read from release.go" {
  echo 'var MinimumSupported = Release{Year: 2025, Minor: 2, Raw: "2025.2"}' >"$FLOOR"
  inventory
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the decision point names the floor" \
    "  [INFO] release floor: $FLOOR MinimumSupported -> 2025.2" \
    "$(marked INFO | grep -F 'release floor')"
}

@test "a release floor of another shape is reported as unparsed" {
  echo 'var MinimumSupported = MustParse("2025.2")' >"$FLOOR"
  inventory
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the decision point says so" \
    "  [INFO] release floor: $FLOOR MinimumSupported -> <unparsed>" \
    "$(marked INFO | grep -F 'release floor')"
}
