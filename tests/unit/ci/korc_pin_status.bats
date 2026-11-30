#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify .claude/skills/bump-korc-pin/scripts/korc-pin-status.sh: the checks
# K1 to K4 over the files that carry the K-ORC pin, the registry and upstream
# checks Q1 to Q3, and the candidate mode. The header of the script describes
# each check.
#
# The script changes to the directory four levels above itself, so each test
# copies it into a temporary tree with the five files it reads. write_pins
# writes them so that they agree, with the image tag branch-main, or with the
# older form of the pin that names the image tag after the commit. A test
# changes what it is about. The list of warnings and failures is compared as
# a whole, so a test also fails on a finding it does not expect.
#
# curl, gh, crane and the clock are fakes. gh and crane always fail, so every
# network check asks curl. It fails like one without a network (exit status
# 6) for each URL that the test gives no answer for. The tests need jq. Left
# out are the answers of gh and crane, and the range that Q4 classifies when
# the Go module and the source are at different commits.
#
# Usage: bin/bats tests/unit/ci/korc_pin_status.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT=".claude/skills/bump-korc-pin/scripts/korc-pin-status.sh"
SOURCE="deploy/bases/operators/sources/k-orc.yaml"
RELEASE="deploy/bases/operators/releases/k-orc.yaml"
GOMOD="operators/c5c3/go.mod"
GOSUM="operators/c5c3/go.sum"
DOCS="docs/reference/infrastructure/infrastructure-manifests.md"
MODULE="github.com/k-orc/openstack-resource-controller/v3"
IMAGE="quay.io/orc/openstack-resource-controller"
QUAY="https://quay.io/api/v1/repository/orc/openstack-resource-controller"
GITHUB="https://api.github.com/repos/k-orc/openstack-resource-controller"

COMMIT="0123456789abcdef0123456789abcdef01234567"
DIGEST="sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
# A pseudo-version of the module at $COMMIT.
PSEUDO="v3.1.1-0.20260102030405-0123456789ab"

CANDIDATE="fedcba9876543210fedcba9876543210fedcba98"
CANDIDATE_DIGEST="sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

# The clock of the script, and the time six days later, each as the number
# and the text that quay answers with.
NOW=1800000000
NOW_TEXT="Fri, 15 Jan 2027 08:00:00 -0000"
IN_SIX_DAYS=1800518400
IN_SIX_DAYS_TEXT="Thu, 21 Jan 2027 08:00:00 -0000"

# What --offline prints for the pins of setup, without the headers.
OFFLINE_REPORT="[PASS] ref.commit = $COMMIT
[INFO] newName = $IMAGE, newTag = branch-main, digest = $DIGEST
[PASS] newTag branch-main is accepted; CI checks branch-main image provenance against ref.commit
[PASS] digest has the sha256:<64 hex> form
[INFO] $MODULE v3.1.0
[INFO] Go API v3.1.0 is managed separately; source/image digest updates do not change Go dependencies
[PASS] $GOSUM carries both hashes for v3.1.0
[PASS] docs link to the source manifest instead of duplicating its changing commit
[PASS] docs name image tag branch-main
[INFO] skipped (--offline or missing jq/curl)
[INFO] pin: source 0123456, image branch-main, go.mod v3.1.0; 0 warning(s)
[PASS] K-ORC pin sites agree"

setup() {
  require_tool jq
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/${SCRIPT%/*}" "$TREE/${SOURCE%/*}" "$TREE/${RELEASE%/*}" \
    "$TREE/${GOMOD%/*}" "$TREE/${DOCS%/*}"
  cp "$PROJECT_ROOT/$SCRIPT" "$TREE/$SCRIPT"
  write_pins "$COMMIT" "$IMAGE" branch-main "$DIGEST" v3.1.0
  stub_on date '-u +%s' --out "$NOW"
  stub_on gh '*' --rc 1
  stub_on crane '*' --rc 1
  stub_on curl '*' --rc 6
}

# write_pins <commit> <image> <tag> <digest> <module version>: the five files,
# which agree with each other.
write_pins() {
  printf 'spec:\n  ref:\n    commit: %s\n' "$1" >"$TREE/$SOURCE"
  printf '      newName: %s\n      newTag: %s\n      digest: %s\n' "$2" "$3" "$4" >"$TREE/$RELEASE"
  printf 'require (\n\t%s %s\n)\n' "$MODULE" "$5" >"$TREE/$GOMOD"
  printf '%s %s h1:a=\n%s %s/go.mod h1:b=\n' "$MODULE" "$5" "$MODULE" "$5" >"$TREE/$GOSUM"
  write_docs "$1" "$3"
}

# write_docs <commit> <tag>: the two rows of the documentation page. The first
# one names both the manifest and the commit, so it fits every image tag.
write_docs() {
  cat >"$TREE/$DOCS" <<EOF
| Source | \`GitRepository\` (commit \`$1\`) of \`sources/k-orc.yaml\` |
| Image | \`$IMAGE:$2\` |
EOF
}

# answer <url> [<stub_on option>...]: what curl answers for the URL.
answer() {
  local url="$1"
  shift
  stub_on curl "* $url" "$@"
}

# run_status [<argument>...]: runs the staged script through run.
run_status() {
  run with_stubs bash "$TREE/$SCRIPT" "$@"
}

# findings: the warnings and failures of the last run, with the line that
# counts the failures.
findings() {
  grep -E '^\[(WARN|FAIL)\]' <<<"$output" || true
}

@test "--offline passes pins that agree and calls nothing over the network" {
  run_status --offline
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "every check reports its result" "$OFFLINE_REPORT" "$(grep '^\[' <<<"$output")"
  assert_eq "the clock is the only fake called" "date -u +%s" "$(stub_calls)"
}

@test "a source on a release tag ends the report after K1" {
  printf 'spec:\n  ref:\n    tag: v3.1.0\n' >"$TREE/$SOURCE"
  run_status
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the script says why the checks do not apply" "
=== K1: Flux GitRepository commit ($SOURCE) ===
[INFO] the source is on release tag v3.1.0 (ref.tag), not a main commit — the main-pin checks do not apply
[INFO] the revert to a release is described in the headers of $SOURCE and $RELEASE" "$output"
}

@test "K1 and K2 fail on a short commit, a foreign tag and a short digest, and warn about the image name" {
  write_pins 0123456789ab quay.io/fork/openstack-resource-controller v3.1.0 sha256:0123 "$PSEUDO"
  run_status --offline
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "each field has a finding of its own" \
    "[FAIL] ref.commit '0123456789ab' is not a 40-hex SHA — hack/ci-deploy-korc.sh refuses any other form
[WARN] newName is 'quay.io/fork/openstack-resource-controller', expected $IMAGE — this script checks quay for the upstream repository only
[FAIL] newTag 'v3.1.0' is neither branch-main nor commit-0123456 — hack/ci-deploy-korc.sh fails every K-ORC leg with 'does not match the pinned commit'
[FAIL] digest 'sha256:0123' is not sha256:<64 hex> — hack/ci-deploy-korc.sh refuses a tag-only pull
[FAIL] 3 K-ORC pin finding(s)" "$(findings)"
}

check_commit() {
  write_pins "$1" "$IMAGE" branch-main "$DIGEST" v3.1.0
  run_status --offline
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the commit is the only finding" \
    "[FAIL] ref.commit '$1' is not a 40-hex SHA — hack/ci-deploy-korc.sh refuses any other form
[FAIL] 1 K-ORC pin finding(s)" "$(findings)"
}
bats_test_function --description "K1 fails on a source with neither a commit nor a release tag" -- check_commit ""
bats_test_function --description "K1 fails on a commit that is one digit too long" -- check_commit "${COMMIT}0"

@test "K3 fails on a go.mod that does not require the module" {
  echo "module github.com/c5c3/cobaltcore/operators/c5c3" >"$TREE/$GOMOD"
  run_status --offline
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the missing module is the only finding" \
    "[FAIL] $GOMOD requires no $MODULE
[FAIL] 1 K-ORC pin finding(s)" "$(findings)"
}

# check_go_sum <text>: go.sum has one line, with the text after the version.
check_go_sum() {
  echo "$MODULE v3.1.0$1" >"$TREE/$GOSUM"
  run_status --offline
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the missing hash is the only finding" \
    "[FAIL] $GOSUM lacks the h1: or /go.mod h1: line for v3.1.0 — run go mod tidy in operators/c5c3
[FAIL] 1 K-ORC pin finding(s)" "$(findings)"
}
bats_test_function --description "K3 fails on a go.sum with the hash of the module alone" -- check_go_sum " h1:a="
bats_test_function --description "K3 fails on a go.sum with the hash of its go.mod alone" -- check_go_sum "/go.mod h1:b="

@test "K3 fails on a released module version beside a commit image tag" {
  write_pins "$COMMIT" "$IMAGE" commit-0123456 "$DIGEST" v3.1.0
  run_status --offline
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the version is the only finding" \
    "[FAIL] go.mod pins v3.1.0, not a main pseudo-version — main-line updates require a Go pseudo-version so Renovate can track its commit
[FAIL] 1 K-ORC pin finding(s)" "$(findings)"
}

@test "K4 fails on documentation that names another commit and another image tag" {
  write_pins "$COMMIT" "$IMAGE" commit-0123456 "$DIGEST" "$PSEUDO"
  write_docs "$CANDIDATE" commit-fedcba9
  run_status --offline
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "each failure quotes the row to change" \
    "[FAIL] docs do not name commit $COMMIT — 1:| Source | \`GitRepository\` (commit \`$CANDIDATE\`) of \`sources/k-orc.yaml\` |
[FAIL] docs do not name $IMAGE:commit-0123456 — 2:| Image | \`$IMAGE:commit-fedcba9\` |
[FAIL] 2 K-ORC pin finding(s)" "$(findings)"
}

@test "K3 warns offline about a module at another commit than the source" {
  write_pins "$COMMIT" "$IMAGE" commit-0123456 "$DIGEST" v3.1.1-0.20260102030405-fedcba987654
  run_status --offline
  assert_eq "a warning alone exits 0" 0 "$status"
  assert_eq "the warning names both commits" \
    "[WARN] go.mod pins fedcba987654, the Flux source pins 0123456789ab — allowed only for an image-only re-pin whose upstream range touches no api/ or config/ file; rerun without --offline to classify" \
    "$(findings)"
}

# The tag listing holds the older build of the tag second, so the check must
# pick the newest one.
@test "Q1 to Q3 pass a current tag, a digest that resolves and the HEAD of main, and Q4 has nothing to classify" {
  answer "$QUAY/tag/?specificTag=commit-0123456" --out "{\"tags\": [
    {\"start_ts\": 1790000000, \"manifest_digest\": \"$DIGEST\"},
    {\"start_ts\": 1780000000, \"end_ts\": 1790000000, \"manifest_digest\": \"$CANDIDATE_DIGEST\"}]}"
  answer "$QUAY/manifest/$DIGEST" --out-raw 200
  answer "$GITHUB/compare/$COMMIT...main" --out '{"status": "identical", "ahead_by": 0}'
  run_status
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "there is no finding" "" "$(findings)"
  assert_line "[PASS] commit-0123456: no expiration set (pushed at epoch 1790000000)"
  assert_line "[PASS] commit-0123456 points at the pinned digest $DIGEST"
  assert_line "[PASS] $IMAGE@$DIGEST resolves"
  assert_line "[PASS] ref.commit is upstream main's HEAD"
  assert_line "[INFO] nothing to classify (go.mod and source agree, or go.mod carries no pseudo-version)"
}

@test "Q1 to Q3 fail on a missing tag, a missing digest and a commit off main" {
  answer "$QUAY/tag/?specificTag=commit-0123456" --out '{"tags": []}'
  answer "$QUAY/manifest/$DIGEST" --out-raw 404
  answer "$GITHUB/compare/$COMMIT...main" --out '{"status": "diverged", "ahead_by": 3}'
  run_status
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "each check has a failure of its own" \
    "[FAIL] $IMAGE:commit-0123456 does not exist on quay (never pushed, or garbage-collected)
[FAIL] $IMAGE@$DIGEST is gone (manifest unknown) — the pull fails with ImagePullBackOff; bump the pin
[FAIL] ref.commit is not an ancestor of upstream main (compare status 'diverged') — a release-branch commit also gets a commit-<sha> tag
[FAIL] 3 K-ORC pin finding(s)" "$(findings)"
}

@test "Q1 fails on an expired tag that points at another digest" {
  answer "$QUAY/tag/?specificTag=commit-0123456" --out "{\"tags\": [{\"start_ts\": 1790000000,
    \"end_ts\": $NOW, \"expiration\": \"$NOW_TEXT\", \"manifest_digest\": \"$CANDIDATE_DIGEST\"}]}"
  run_status
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the expiry and the digest are the only findings" \
    "[FAIL] commit-0123456: expired $NOW_TEXT — quay garbage-collects the manifest; every ci-deploy-korc.sh leg ends in ImagePullBackOff
[FAIL] commit-0123456 points at $CANDIDATE_DIGEST, the manifest pins $DIGEST — re-resolve the digest
[FAIL] 2 K-ORC pin finding(s)" "$(findings)"
}

@test "--warn-days moves the threshold below which Q1 warns about the expiry" {
  answer "$QUAY/tag/?specificTag=commit-0123456" --out "{\"tags\": [{\"start_ts\": 1790000000,
    \"end_ts\": $IN_SIX_DAYS, \"expiration\": \"$IN_SIX_DAYS_TEXT\", \"manifest_digest\": \"$DIGEST\"}]}"
  run_status
  assert_eq "a warning alone exits 0" 0 "$status"
  assert_eq "six days are a warning with the default threshold of 7 days" \
    "[WARN] commit-0123456: expires $IN_SIX_DAYS_TEXT (6 days left, threshold 7) — bump the pin before it lapses" \
    "$(findings)"

  run_status --warn-days 6
  assert_eq "the script exits 0 with a threshold of 6 days" 0 "$status"
  assert_eq "six days are no finding then" "" "$(findings)"
  assert_line "[PASS] commit-0123456: expires $IN_SIX_DAYS_TEXT (6 days left)"
}

# setup gives curl no answer but the failure without a network.
@test "a curl without a network skips Q1, Q2 and Q3" {
  run_status
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "there is no finding" "" "$(findings)"
  assert_line "[INFO] quay.io unreachable — tag commit-0123456 not checked (skipped)"
  assert_line "[INFO] registry unreachable — digest not checked (skipped)"
  assert_line "[INFO] GitHub unreachable — main ancestry not checked (skipped)"
  assert_eq "each check makes one request, with a time limit" \
    "-fsS --max-time 20 $QUAY/tag/?specificTag=commit-0123456
-sS -o /dev/null -w %{http_code} --max-time 20 $QUAY/manifest/$DIGEST
-fsS --max-time 20 -H Accept: application/vnd.github+json $GITHUB/compare/$COMMIT...main" \
    "$(stub_calls curl)"
}

# check_path [<tool>]: the PATH holds the tools that the script needs without
# a network, and this one. with_stubs finds the fake curl, not the real one.
check_path() {
  local tool bin="$BATS_TEST_TMPDIR/bin"
  mkdir "$bin"
  for tool in awk cut date dirname grep "$@"; do
    ln -s "$(with_stubs command -v "$tool")" "$bin/$tool"
  done
  run env PATH="$bin" "$BASH" "$TREE/$SCRIPT"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the missing tools come first, then the report of --offline" \
    "[INFO] jq or curl not on PATH — network checks skipped
$OFFLINE_REPORT" "$(grep '^\[' <<<"$output")"
}
bats_test_function --description "a PATH without jq and curl skips the network checks" -- check_path
bats_test_function --description "a PATH without jq skips the network checks" -- check_path curl
bats_test_function --description "a PATH without curl skips the network checks" -- check_path jq

@test "--candidate needs the network" {
  run_status --offline --candidate main
  assert_eq "the script exits 0" 0 "$status"
  assert_line "=== Candidate main ==="
  assert_line "[INFO] candidate mode needs quay.io and GitHub — skipped"
}

@test "--candidate warns about a range that touches api/ and config/ and prints the edit set" {
  answer "$GITHUB/commits/main" --out "{\"sha\": \"$CANDIDATE\",
    \"commit\": {\"committer\": {\"date\": \"2026-01-02T03:04:05Z\"}, \"message\": \"Add a field\"}}"
  answer "$GITHUB/compare/$CANDIDATE...main" --out '{"status": "identical", "ahead_by": 0}'
  answer "$GITHUB/compare/$COMMIT...$CANDIDATE" --out '{"status": "ahead", "ahead_by": 2,
    "files": [{"filename": "api/v1alpha1/user_types.go"}, {"filename": "config/crd/users.yaml"},
      {"filename": "docs/api/users.md"}]}'
  answer "$QUAY/tag/?specificTag=commit-fedcba9" \
    --out "{\"tags\": [{\"start_ts\": 1790000000, \"manifest_digest\": \"$CANDIDATE_DIGEST\"}]}"
  run_status --candidate main
  assert_eq "a warning alone exits 0" 0 "$status"
  assert_eq "the range is the only finding" \
    "[WARN] the range touches api/ or config/ — move the Go module, go mod tidy, build and vet c5c3, and review the CRD consumers:" \
    "$(findings)"
  assert_eq "the warning lists the files under api/ and config/ alone, and the edit set follows" \
    "         api/v1alpha1/user_types.go
         config/crd/users.yaml

=== Candidate edit set (move in one commit) ===
[INFO] $SOURCE: commit: $CANDIDATE
[INFO] $RELEASE: newTag: branch-main (unchanged)
[INFO] $RELEASE: digest: $CANDIDATE_DIGEST (index of commit-fedcba9)
[INFO] $GOMOD: (cd operators/c5c3 && go get $MODULE@fedcba987654 && go mod tidy)" \
    "$(sed -e '1,/^\[WARN\]/d' -e '/^=== Summary/,$d' <<<"$output")"
}

@test "--candidate fails on a name that is no commit" {
  answer "$GITHUB/commits/no-such-commit" --rc 22
  answer "$GITHUB" --out '{}'
  run_status --candidate no-such-commit
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "the unknown name is the only finding" \
    "[FAIL] 'no-such-commit' names no commit in k-orc/openstack-resource-controller
[FAIL] 1 K-ORC pin finding(s)" "$(findings)"
}

check_usage() {
  local message="$1"
  shift
  run --separate-stderr with_stubs bash "$TREE/$SCRIPT" "$@"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "stderr holds the message alone" "$message" "$stderr"
  assert_eq "no check runs" "" "$output$(stub_calls)"
}

# The path of the script in the usage line is known in the test only.
check_usage_line() {
  check_usage "usage: $TREE/$SCRIPT [--offline] [--warn-days N] [--candidate <sha|main>]" "$1"
}
for arg in --bogus --warn-days; do
  bats_test_function --description "$arg alone prints the usage line and exits 2" -- check_usage_line "$arg"
done
bats_test_function --description "--warn-days x names the value and exits 2" -- \
  check_usage "--warn-days needs a non-negative integer, got 'x'" --warn-days x
