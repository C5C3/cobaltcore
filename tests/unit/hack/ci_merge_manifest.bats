#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-merge-manifest.sh, which merges the per-platform digests of
# an image into one manifest and writes its digest to GITHUB_OUTPUT:
#   - every digest goes into one manifest under every tag, and the first tag,
#     or INSPECT_TAG, is inspected for the digest
#   - an empty digest directory fails before docker is called
#   - a failed create and an inspect without a digest are retried after 5 and
#     15 s, and the third failure ends the run
#   - each required variable must be set
#
# Each run has two digest files, a docker fake that answers with the digest of
# the merged manifest, a sleep fake, and a GITHUB_OUTPUT file of its own that
# already holds a line. No registry is reached.
#
# Usage: bin/bats tests/unit/hack/ci_merge_manifest.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

# The one variable of the script that setup does not set.
unset INSPECT_TAG

SCRIPT="$PROJECT_ROOT/hack/ci-merge-manifest.sh"
CREATE='buildx imagetools create -t ghcr.io/c5c3/demo:1.2.3 -t ghcr.io/c5c3/demo:latest ghcr.io/c5c3/demo@sha256:aa11 ghcr.io/c5c3/demo@sha256:bb22'
INSPECT='buildx imagetools inspect ghcr.io/c5c3/demo:1.2.3 --format {{json .Manifest.Digest}}'
MERGED='Created manifest for ghcr.io/c5c3/demo: sha256:cc33'

setup() {
  export IMAGE=ghcr.io/c5c3/demo
  export TAGS='ghcr.io/c5c3/demo:1.2.3 ghcr.io/c5c3/demo:latest'
  export DIGEST_DIR="$BATS_TEST_TMPDIR/digests"
  export GITHUB_OUTPUT="$BATS_TEST_TMPDIR/output"
  mkdir "$DIGEST_DIR"
  : >"$DIGEST_DIR/aa11"
  : >"$DIGEST_DIR/bb22"
  echo 'earlier=step' >"$GITHUB_OUTPUT"
  stub_on sleep '*'
  stub_on docker 'buildx imagetools create *'
  stub_on docker 'buildx imagetools inspect *' --out '"sha256:cc33"'
}

@test "it merges the digests under every tag and writes the digest" {
  run with_stubs bash "$SCRIPT"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it names the image and the digest" "$MERGED" "$output"
  assert_eq "it creates the manifest from both digests and inspects the first tag" \
    "docker $CREATE
docker $INSPECT" "$(stub_calls)"
  assert_eq "it appends the digest to GITHUB_OUTPUT" \
    "earlier=step
digest=sha256:cc33" "$(cat "$GITHUB_OUTPUT")"
}

@test "INSPECT_TAG chooses the tag that is inspected" {
  export INSPECT_TAG=ghcr.io/c5c3/demo:latest
  run with_stubs bash "$SCRIPT"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it names the image and the digest" "$MERGED" "$output"
  assert_eq "it inspects the tag" \
    "docker $CREATE
docker buildx imagetools inspect ghcr.io/c5c3/demo:latest --format {{json .Manifest.Digest}}" \
    "$(stub_calls)"
}

@test "an empty digest directory fails before docker is called" {
  rm "$DIGEST_DIR"/*
  run with_stubs bash "$SCRIPT"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the directory" "::error::No digests found in $DIGEST_DIR" "$output"
  assert_eq "it calls no docker" "" "$(stub_calls)"
}

@test "a failed create is retried after 5 and 15 seconds" {
  stub_on docker 'buildx imagetools create *' --rc 1 --times 2
  run with_stubs bash "$SCRIPT"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it warns before each retry" \
    "::warning::imagetools create attempt 1 failed; retrying in 5s
::warning::imagetools create attempt 2 failed; retrying in 15s
$MERGED" "$output"
  assert_eq "it waits before each retry" \
    "docker $CREATE
sleep 5
docker $CREATE
sleep 15
docker $CREATE
docker $INSPECT" "$(stub_calls)"
}

@test "three failed creates fail the run" {
  stub_on docker 'buildx imagetools create *' --rc 1
  run --separate-stderr with_stubs bash "$SCRIPT"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it gives up on stderr" \
    "::error::imagetools create failed after 3 attempts" "$stderr"
  assert_eq "it tries three times and inspects nothing" \
    "docker $CREATE
sleep 5
docker $CREATE
sleep 15
docker $CREATE" "$(stub_calls)"
  assert_eq "it writes no digest" "earlier=step" "$(cat "$GITHUB_OUTPUT")"
}

@test "an inspect with an empty digest is retried" {
  # A create that was retried leaves the first wait of the inspect at 5 s.
  stub_on docker 'buildx imagetools create *' --rc 1 --times 1
  stub_on docker 'buildx imagetools inspect *' --out '""' --times 1
  run with_stubs bash "$SCRIPT"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it warns before each retry" \
    "::warning::imagetools create attempt 1 failed; retrying in 5s
::warning::imagetools inspect attempt 1 failed; retrying in 5s
$MERGED" "$output"
  assert_eq "it waits before each retry" \
    "docker $CREATE
sleep 5
docker $CREATE
docker $INSPECT
sleep 5
docker $INSPECT" "$(stub_calls)"
}

@test "three inspects with an empty digest fail the run" {
  stub_on docker 'buildx imagetools inspect *' --out '""'
  # The registry does not know the tag yet, so the first one fails.
  stub_on docker 'buildx imagetools inspect *' --rc 1 --times 1
  run with_stubs bash "$SCRIPT"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the tag after two warnings" \
    "::warning::imagetools inspect attempt 1 failed; retrying in 5s
::warning::imagetools inspect attempt 2 failed; retrying in 15s
::error::Failed to extract digest from ghcr.io/c5c3/demo:1.2.3 after 3 attempts" "$output"
  assert_eq "it waits before each retry" \
    "docker $CREATE
docker $INSPECT
sleep 5
docker $INSPECT
sleep 15
docker $INSPECT" "$(stub_calls)"
  assert_eq "it writes no digest" "earlier=step" "$(cat "$GITHUB_OUTPUT")"
}

# check_required <variable> <hint>
# The script fails before any docker call when the variable is not set.
check_required() {
  run with_stubs env -u "$1" bash "$SCRIPT"
  assert_nonzero_exit "the script fails" "$status"
  assert_contains "it says that $1 is required" "$output" "$1: $1 is required ($2)"
  assert_eq "it calls no docker" "" "$(stub_calls)"
}
bats_test_function --description "a run without IMAGE fails" -- \
  check_required IMAGE 'e.g. ghcr.io/c5c3/keystone-federation-proxy'
bats_test_function --description "a run without DIGEST_DIR fails" -- \
  check_required DIGEST_DIR 'path to digest directory'
bats_test_function --description "a run without TAGS fails" -- \
  check_required TAGS 'space-separated list of full tag references'
