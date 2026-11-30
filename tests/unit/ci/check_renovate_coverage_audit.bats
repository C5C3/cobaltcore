#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the check-renovate-coverage audit on a staged tree.
#
# The audit cds to the directory four levels above itself, so each case runs a
# copy of it in a temporary tree. The tree holds a renovate.json with two
# custom managers, the flux and the nix manager, and one file of each kind the
# rules R1 to R9 read, all of them covered. A case changes one thing and
# asserts the exit status, every [FAIL] line and the summary that counts them.
#
# The tree is no git checkout, so the audit matches the file patterns against
# every file on disk. The tests need jq; the last one runs the audit with a
# PATH that does not hold it. They leave out the inventory of the tool pins at
# the end of the output.
#
# Usage: bin/bats tests/unit/ci/check_renovate_coverage_audit.bats

load '../../lib/bats/common'

SKILL_DIR=".claude/skills/check-renovate-coverage/scripts"
AUDIT="$SKILL_DIR/audit-renovate-coverage.sh"

# The two custom managers as the audit labels them. The first one captures
# the dependency name at run time, so its file pattern stands in for it.
SOURCE_REFS='customManagers[0] (/releases/.*/source-refs\.yaml$/)'
KIND='customManagers[1] (kubernetes-sigs/kind)'

# A git hook exports these, and they would point the git ls-files of the audit
# at the outer repository.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY

# The covered tree, which each test copies.
setup_file() {
  local tree="$BATS_FILE_TMPDIR/tree"
  mkdir -p "$tree/$SKILL_DIR" "$tree/.github/workflows" "$tree/deploy/bases/devstack/base" \
    "$tree/hack" "$tree/releases/2026.1" "$tree/tests/unit/renovate"
  cp "$PROJECT_ROOT/$AUDIT" "$tree/$AUDIT"
  cat >"$tree/renovate.json" <<'EOF'
{
  "flux": {"managerFilePatterns": ["/^deploy/bases/.+\\.yaml$/"]},
  "nix": {"enabled": true, "lockFileMaintenance": {"enabled": true}},
  "customManagers": [
    {
      "managerFilePatterns": ["/releases/.*/source-refs\\.yaml$/"],
      "matchStrings": ["(?m)^(?<depName>[\\w.-]+):\\s*\"(?<currentValue>\\d+\\.\\d+\\.\\d+)\""]
    },
    {
      "managerFilePatterns": ["/hack/install-tools\\.sh$/"],
      "matchStrings": ["KIND_VERSION=\"(?<currentValue>v[\\d.]+)\""],
      "depNameTemplate": "kubernetes-sigs/kind"
    }
  ],
  "packageRules": [
    {
      "matchFileNames": ["releases/**/source-refs.yaml"],
      "matchUpdateTypes": ["major"],
      "enabled": false
    },
    {"matchDepNames": ["kubernetes-sigs/kind"], "automerge": true},
    {"matchManagers": ["nix"], "automerge": true}
  ]
}
EOF
  printf '# Git refs\n\nkeystone: "29.0.0"\n' >"$tree/releases/2026.1/source-refs.yaml"
  printf 'KIND_VERSION="v0.33.0"\n' >"$tree/hack/install-tools.sh"
  # One release per form that R8 accepts: x.y.z, a range from >= on, a chartRef.
  {
    write_release '"1.2.3"'
    printf -- '---\n'
    write_release '">=1.2.3 <2.0.0"'
    printf -- '---\nkind: HelmRelease\nspec:\n  chartRef:\n    name: app\n'
  } >"$tree/deploy/bases/devstack/base/app.yaml"
  printf 'KIND_VERSION ?= v0.33.0\n' >"$tree/Makefile"
  printf 'env:\n  KIND_VERSION: v0.33.0\n' >"$tree/.github/workflows/ci.yaml"
  printf '{"nodes": {"nixpkgs": {"original": {"type": "github"}}, "root": {}}}\n' >"$tree/flake.lock"
  printf 'releases/2026.1/source-refs.yaml\n' >"$tree/tests/unit/renovate/source_refs_test.sh"
  printf 'KIND_VERSION\n' >"$tree/tests/unit/renovate/kind_test.sh"
  # R6 drops what more than half of the tests name, so without this test the
  # removal of kind_test.sh would leave the other manager uncovered, too.
  : >"$tree/tests/unit/renovate/unrelated_test.sh"
}

setup() {
  require_tool jq
  TREE="$BATS_TEST_TMPDIR/tree"
  cp -R "$BATS_FILE_TMPDIR/tree" "$TREE"
}

# write_release [<version>]: print a HelmRelease with that chart version, or
# without one.
write_release() {
  printf 'kind: HelmRelease\nspec:\n  chart:\n    spec:\n      chart: app\n'
  [ -z "${1:-}" ] || printf '      version: %s\n' "$1"
}

# edit_renovate <jq-filter>: change the renovate.json of the tree.
edit_renovate() {
  jq "$1" "$TREE/renovate.json" >"$BATS_TEST_TMPDIR/renovate.json"
  mv "$BATS_TEST_TMPDIR/renovate.json" "$TREE/renovate.json"
}

# run_audit [VAR=value...]: run the staged audit with the variables in its
# environment. The ceiling keeps git from finding a checkout that holds the
# temporary directory.
run_audit() {
  run env LC_ALL=C GIT_CEILING_DIRECTORIES="$BATS_TEST_TMPDIR" "$@" bash "$TREE/$AUDIT"
}

# assert_clean: the audit exited 0, its last line says so, and it printed no
# [FAIL] line.
assert_clean() {
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the summary is the last line" "[PASS] no Renovate-coverage findings" \
    "${lines[${#lines[@]} - 1]}"
  assert_not_contains "no [FAIL] line" "$output" "[FAIL]"
}

# assert_findings <finding>...: the audit exited 1, and its [FAIL] lines are
# the findings in this order and the summary with their number.
assert_findings() {
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the [FAIL] lines are the findings and their count" \
    "$(printf '[FAIL] %s\n' "$@" "$# Renovate-coverage finding(s)")" \
    "$(grep '^\[FAIL\]' <<<"$output")"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a covered tree without a git index passes every rule and exits 0" {
  run_audit
  assert_clean
  assert_line "[INFO] no git index — matching managerFilePatterns against every file on disk"
  assert_line "[PASS] releases/2026.1/source-refs.yaml: 'keystone: \"29.0.0\"' matches source-refs regex"
  assert_line "[PASS] hack/install-tools.sh:KIND_VERSION claimed by a customManager managerFilePatterns entry"
  assert_line "[PASS] deploy/bases/devstack/base/app.yaml: version literal claimed by the flux manager"
  assert_line "[PASS] $SOURCE_REFS: 1 tracked file(s); paired by packageRules[0] via matchFileNames 'releases/**/source-refs.yaml' (releases/2026.1/source-refs.yaml)"
  assert_line "[PASS] $KIND: 1 tracked file(s); paired by packageRules[1] via matchDepNames 'kubernetes-sigs/kind'"
  assert_line "[PASS] source-refs.yaml has a major-bump-disable packageRule"
  assert_line "[PASS] $SOURCE_REFS: covered by source_refs_test.sh"
  assert_line "[PASS] $KIND: covered by kind_test.sh"
  assert_line "[PASS] KIND_VERSION in lockstep: Makefile v0.33.0 == ci.yaml v0.33.0"
  assert_line "[PASS] deploy/bases/devstack/base/app.yaml: chart version 1.2.3 owned by the flux manager"
  assert_line "[PASS] deploy/bases/devstack/base/app.yaml: chart version >=1.2.3 <2.0.0 owned by the flux manager"
  assert_line "[PASS] R9: flake.lock input nixpkgs has original.type github"
}

@test "a repository without renovate.json is one [FAIL] and exit 1" {
  rm "$TREE/renovate.json"
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it stops after the missing file" "[FAIL] missing renovate.json at repo root" "$output"
}

@test "R1 names a line of source-refs.yaml that is no x.y.z pin" {
  printf 'nova: "33.0"\n' >>"$TREE/releases/2026.1/source-refs.yaml"
  run_audit
  assert_findings \
    "releases/2026.1/source-refs.yaml: 'nova: \"33.0\"' does not match source-refs customManager regex"
}

# The first rule is for minor bumps, the second one does not disable the bump,
# and the third one is for another file.
@test "R5 fails when no rule disables the major bumps of source-refs.yaml" {
  edit_renovate '.packageRules[0] as $rule
    | .packageRules[0].matchUpdateTypes = ["minor"]
    | .packageRules += [$rule + {"enabled": true}, $rule + {"matchFileNames": ["hack/**"]}]'
  run_audit
  assert_findings \
    "source-refs.yaml has no packageRule disabling major bumps — accidental release.major bumps will land"
}

# No manager claims hack/other.sh, so each constant that R2 took for a pin
# would be a finding. The literal default of BAR_VERSION is a pin.
@test "R2 names the unclaimed pins and none of the values resolved at run time" {
  cat >"$TREE/hack/other.sh" <<'EOF'
X_VERSION="$(cmd)"
Y_VERSION="${Y:?}"
Z_VERSION="${Z:-}"
FOO_VERSION="1.2.3"
BAR_VERSION="${BAR:-1.2.3}"
EOF
  run_audit
  assert_findings "hack/other.sh:FOO_VERSION not claimed by any customManager — pin will not be bumped" \
    "hack/other.sh:BAR_VERSION not claimed by any customManager — pin will not be bumped"
}

# The flux manager reads the file, but takes versions from HelmReleases only,
# and the one inside this resource, as in flux-web.yaml, is none.
@test "R3 fails on a version of a resource that is no HelmRelease" {
  printf 'kind: ResourceSet\nspec:\n  inputs:\n    - version: "1.2.3"\n  resources:\n    - spec: {}\n      kind: HelmRelease\n' \
    >"$TREE/deploy/bases/devstack/base/web.yaml"
  run_audit
  assert_findings \
    "deploy/bases/devstack/base/web.yaml: version literal not claimed by any customManager or the flux manager"
}

@test "R4 names a custom manager that matches no file" {
  rm "$TREE/releases/2026.1/source-refs.yaml"
  run_audit
  assert_findings "$SOURCE_REFS: managerFilePatterns match no tracked file — dead manager"
}

# The first rule names the dependency for other files, the third one for
# another manager, and the second one names another dependency.
@test "R4 names a custom manager that no package rule applies to" {
  edit_renovate '.packageRules[0].matchDepNames = ["kubernetes-sigs/kind"]
    | .packageRules[1].matchDepNames = ["kubernetes-sigs/cri-tools"]
    | .packageRules[2].matchDepNames = ["kubernetes-sigs/kind"]'
  run_audit
  assert_findings "$KIND: 1 tracked file(s) but no packageRules entry applies — updates land untriaged"
}

@test "R6 names a custom manager without a test and what a test would name" {
  rm "$TREE/tests/unit/renovate/kind_test.sh"
  run_audit
  assert_findings "$KIND: no test under tests/unit/renovate/ singles it out (needles: KIND_VERSION,hack/install-tools.sh,kubernetes-sigs/kind)"
}

@test "R6 fails without the directory tests/unit/renovate/" {
  rm -r "$TREE/tests/unit/renovate"
  run_audit
  assert_findings "missing tests/unit/renovate/ directory"
}

@test "R7 fails on a pin that differs between the Makefile and ci.yaml" {
  printf 'env:\n  KIND_VERSION: v0.32.0\n' >"$TREE/.github/workflows/ci.yaml"
  run_audit
  assert_findings \
    "KIND_VERSION drifted: Makefile v0.33.0 != ci.yaml v0.32.0 — local dev and CI run different tool versions"
}

# The custom manager also claims once.yaml and twice.yaml. The flux manager is
# off for once.yaml, but for twice.yaml only its major bumps are.
@test "R8 fails on a chart version that is missing, a range, claimed twice or unowned" {
  local releases="deploy/bases/operators/releases"
  mkdir -p "$TREE/$releases" "$TREE/deploy/overlays/kind"
  write_release >"$TREE/$releases/missing.yaml"
  write_release 1.2.3 >"$TREE/$releases/once.yaml"
  write_release '"1.2.3 - 1.9.0"' >"$TREE/$releases/range.yaml"
  write_release 1.2.3 >"$TREE/$releases/twice.yaml"
  edit_renovate '.customManagers[1].managerFilePatterns += ["/^deploy/bases/operators/releases/(once|twice)\\.yaml$/"]
    | {"matchManagers": ["flux"], "enabled": false} as $off
    | .packageRules += [$off + {"matchFileNames": ["deploy/bases/operators/releases/once.yaml"]},
        $off + {"matchFileNames": ["deploy/bases/operators/releases/twice.yaml"], "matchUpdateTypes": ["major"]}]'
  write_release 1.2.3 >"$TREE/deploy/overlays/kind/unowned.yaml"
  run_audit
  assert_findings \
    "$releases/missing.yaml: a HelmRelease carries neither a chart version nor a chartRef" \
    "$releases/range.yaml: chart version \"1.2.3 - 1.9.0\" is neither x.y.z nor >=…; Renovate skips it as invalid-value on an OCI source" \
    "$releases/twice.yaml: chart version 1.2.3 claimed twice (a customManager and the flux manager); list the file in the matchFileNames of the flux rule with enabled: false" \
    "deploy/overlays/kind/unowned.yaml: chart version 1.2.3 is unowned: no customManager reads the file and the flux manager does not claim it"
  assert_line "[PASS] $releases/once.yaml: chart version 1.2.3 owned by a customManager"
}

@test "R9 fails without flake.lock" {
  rm "$TREE/flake.lock"
  run_audit
  assert_findings "R9: flake.lock is missing"
}

@test "R9 names a flake.lock input of another type than github" {
  printf '{"nodes": {"nixpkgs": {"original": {"type": "git"}}, "root": {}}}\n' >"$TREE/flake.lock"
  run_audit
  assert_findings "R9: flake.lock input nixpkgs has original.type git, not github"
}

@test "without jq R4, R6, R8 and R9 are skipped with an [INFO] each" {
  local tool
  # Every tool the audit runs without jq.
  mkdir "$BATS_TEST_TMPDIR/bin"
  for tool in bash dirname grep sed sort tr; do
    ln -s "$(command -v "$tool")" "$BATS_TEST_TMPDIR/bin/$tool"
  done
  # Without jq the audit does not read what the flux manager claims, so the
  # only file of that manager goes.
  rm "$TREE/deploy/bases/devstack/base/app.yaml"
  run_audit PATH="$BATS_TEST_TMPDIR/bin"
  assert_clean
  assert_line "[INFO] jq not on PATH — falling back to grep-only inspection (less precise)"
  assert_line "[INFO] skipping R4: jq not available"
  assert_line "[INFO] skipping R6: jq not available"
  assert_line "[INFO] R8 skipped (needs jq)"
  assert_line "[INFO] R9: jq not on PATH, skipped"
}
