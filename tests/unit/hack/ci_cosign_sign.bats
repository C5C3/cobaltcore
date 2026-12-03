#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-cosign-sign.sh with a stubbed cosign on PATH:
#   - a signature that cosign writes and verifies runs `cosign sign --yes` and
#     then `cosign verify` against the issuer of GitHub Actions and the
#     subject https://github.com/<GITHUB_WORKFLOW_REF>, for a branch and for a
#     tag, keeps cosign's stderr and discards the payloads verify prints;
#   - a failed sign is retried until it succeeds, with a ::warning:: per retry,
#     and so is a failed verify;
#   - the retries stop at COSIGN_ATTEMPTS with an ::error:: and cosign's exit
#     status, and a sign that never succeeds is never verified;
#   - a verify that never succeeds fails with an ::error:: naming the identity
#     and cosign's exit status;
#   - a missing or malformed digest reference, a missing GITHUB_WORKFLOW_REF
#     and a bad COSIGN_ATTEMPTS or COSIGN_DELAY fail before cosign runs.
#
# Signing runs on development pushes and release candidate dispatches.
#
# Usage: bin/bats tests/unit/hack/ci_cosign_sign.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SIGN_SH="$PROJECT_ROOT/hack/ci-cosign-sign.sh"

REF="ghcr.io/c5c3/keystone-operator@sha256:093a120f0123456789abcdef0123456789abcdef0123456789abcdef01234567"
MAIN_REF="C5C3/cobaltcore/.github/workflows/ci.yaml@refs/heads/main"
TAG_REF="C5C3/cobaltcore/.github/workflows/ci.yaml@refs/tags/v0.1.0"
ISSUER="https://token.actions.githubusercontent.com"
USAGE="usage: hack/ci-cosign-sign.sh <repository>@sha256:<digest>"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stub
# Writes a cosign stub. Each call plays the next outcome of COSIGN_STUB_SIGN or
# COSIGN_STUB_VERIFY, by subcommand (space-separated; the last one repeats;
# default ok): ok exits 0, and on verify prints a payload to stdout as cosign
# does; fail prints an error to stderr and exits 3. The script exits 0 or 2 on
# its own, so an exit 3 is cosign's status passed on.
make_stub() {
  stub_script cosign <<'STUB'
sub="$1"
case "$sub" in
  sign) outcomes="${COSIGN_STUB_SIGN:-ok}" ;;
  verify) outcomes="${COSIGN_STUB_VERIFY:-ok}" ;;
  *) exit 99 ;;
esac
n="$(grep -c "^$sub " "$STUB_DIR/calls/cosign")"
set -- $outcomes
while [ "$n" -gt 1 ] && [ $# -gt 1 ]; do
  shift
  n=$((n - 1))
done
case "$1" in
  ok)
    if [ "$sub" = verify ]; then
      echo "STUB-VERIFY-PAYLOAD"
    fi
    exit 0
    ;;
  fail)
    echo "Error: stub $sub failed" >&2
    exit 3
    ;;
esac
exit 99
STUB
}

# run_sign <workflow ref | -> [args...]
# Runs the sign script with the stub dir prepended to PATH, no retry delay
# unless COSIGN_DELAY is set, and GITHUB_WORKFLOW_REF set to the given value,
# or unset for "-". The test-shell job runs inside GitHub Actions, where the
# runner sets GITHUB_WORKFLOW_REF, so the helper never inherits it. Echoes
# combined stdout/stderr; returns the script's exit status.
run_sign() {
  local workflow_ref="$1"
  shift
  (
    PATH="$STUB_DIR/bin:$PATH"
    COSIGN_DELAY="${COSIGN_DELAY:-0}"
    export PATH COSIGN_DELAY
    if [ "$workflow_ref" = "-" ]; then
      unset GITHUB_WORKFLOW_REF
    else
      export GITHUB_WORKFLOW_REF="$workflow_ref"
    fi
    bash "$SIGN_SH" "$@"
  ) 2>&1
}

# calls_of <subcommand>
# Echoes how many times the cosign stub ran the subcommand.
calls_of() {
  stub_calls cosign | grep -c "^$1 "
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a signature cosign writes and verifies runs sign, then verify against the workflow identity" {
  make_stub

  run run_sign "$MAIN_REF" "$REF"

  assert_eq "the script exits 0" "0" "$status"
  assert_eq "cosign ran sign, then verify, once each" \
    "sign --yes $REF
verify --certificate-oidc-issuer $ISSUER --certificate-identity https://github.com/$MAIN_REF $REF" \
    "$(stub_calls cosign)"
  assert_contains "the log names the reference and the identity" "$output" \
    "Signed $REF; verified against https://github.com/$MAIN_REF"
  assert_not_contains "no retry warning on success" "$output" "::warning::"
  assert_not_contains "the payloads verify prints stay out of the log" "$output" "STUB-VERIFY-PAYLOAD"
}

@test "a reusable component publisher verifies its own signing identity" {
  make_stub
  local signer_ref="C5C3/cobaltcore/.github/workflows/component-release.yaml@refs/heads/release/0.1"
  COSIGN_WORKFLOW_REF="$signer_ref" run run_sign "C5C3/cobaltcore/.github/workflows/ci.yaml@refs/heads/release/0.1" "$REF"
  assert_eq "the script exits 0" "0" "$status"
  assert_file_contains_fixed "verify gets the reusable workflow identity" "$STUB_DIR/calls/cosign" \
    "--certificate-identity https://github.com/$signer_ref $REF"
}

@test "on a tag push the identity ends in the tag ref" {
  make_stub

  run run_sign "$TAG_REF" "$REF"

  assert_eq "the script exits 0" "0" "$status"
  assert_file_contains_fixed "verify gets the tag identity" "$STUB_DIR/calls/cosign" \
    "--certificate-identity https://github.com/C5C3/cobaltcore/.github/workflows/ci.yaml@refs/tags/v0.1.0 $REF"
  assert_contains "the log names the tag identity" "$output" \
    "verified against https://github.com/$TAG_REF"
}

@test "a failed sign is retried until it succeeds" {
  make_stub

  COSIGN_STUB_SIGN="fail fail ok" run run_sign "$MAIN_REF" "$REF"

  assert_eq "the script exits 0 once the third sign succeeds" "0" "$status"
  assert_eq "sign ran three times" "3" "$(calls_of sign)"
  assert_eq "verify ran once" "1" "$(calls_of verify)"
  assert_contains "the first retry is announced" "$output" "::warning::cosign sign attempt 1 of $REF failed; retrying in 0s"
  assert_contains "the second retry is announced" "$output" "::warning::cosign sign attempt 2 of"
  assert_not_contains "no error once the sign succeeds" "$output" "::error::"
}

@test "the pause starts at COSIGN_DELAY and triples per retry" {
  make_stub
  # sleep is stubbed too, so the pauses the script announces take no time.
  stub_on sleep '*'

  COSIGN_DELAY=5 COSIGN_STUB_SIGN="fail fail ok" run run_sign "$MAIN_REF" "$REF"

  assert_contains "the first pause is COSIGN_DELAY" "$output" "attempt 1 of $REF failed; retrying in 5s"
  assert_contains "the second pause is three times as long" "$output" "attempt 2 of $REF failed; retrying in 15s"
}

@test "the sign retries stop at COSIGN_ATTEMPTS, and nothing is verified" {
  make_stub

  COSIGN_STUB_SIGN=fail run run_sign "$MAIN_REF" "$REF"

  assert_eq "the script exits with cosign's status" "3" "$status"
  assert_eq "sign ran the default three times" "3" "$(calls_of sign)"
  assert_eq "verify never ran" "0" "$(calls_of verify)"
  assert_contains "the give-up is an ::error::" "$output" \
    "::error::cosign sign of $REF failed after 3 attempts"
  assert_contains "cosign's error reaches the log" "$output" "Error: stub sign failed"
  assert_not_contains "nothing claims a signature" "$output" "Signed "

  stub_calls_clear
  COSIGN_ATTEMPTS=1 COSIGN_STUB_SIGN=fail run run_sign "$MAIN_REF" "$REF"

  assert_nonzero_exit "the script fails with COSIGN_ATTEMPTS=1" "$status"
  assert_eq "COSIGN_ATTEMPTS=1 runs sign once" "1" "$(calls_of sign)"
  assert_not_contains "COSIGN_ATTEMPTS=1 retries nothing" "$output" "::warning::"
}

@test "a verify that never succeeds fails with the identity in the error" {
  make_stub

  COSIGN_STUB_VERIFY=fail run run_sign "$MAIN_REF" "$REF"

  assert_eq "the script exits with cosign's status" "3" "$status"
  assert_eq "sign ran once" "1" "$(calls_of sign)"
  assert_eq "verify ran three times" "3" "$(calls_of verify)"
  assert_contains "each verify retry is announced" "$output" "::warning::cosign verify attempt 2 of $REF failed"
  assert_contains "the give-up names the reference and the identity" "$output" \
    "::error::cosign verify of $REF against https://github.com/$MAIN_REF failed after 3 attempts"
  assert_contains "cosign's stderr stays in the log" "$output" "Error: stub verify failed"
  assert_not_contains "nothing claims a signature" "$output" "Signed "
}

@test "a failed verify is retried until it succeeds, without a second sign" {
  make_stub

  COSIGN_STUB_VERIFY="fail ok" run run_sign "$MAIN_REF" "$REF"

  assert_eq "the script exits 0 once the second verify succeeds" "0" "$status"
  assert_eq "sign ran once" "1" "$(calls_of sign)"
  assert_eq "verify ran twice" "2" "$(calls_of verify)"
  assert_eq "the one retry is announced once" "1" \
    "$(grep -cF "::warning::cosign verify attempt 1 of $REF failed" <<<"$output")"
  assert_contains "the log names the reference and the identity" "$output" \
    "Signed $REF; verified against https://github.com/$MAIN_REF"
  assert_not_contains "no error once the verify succeeds" "$output" "::error::"
}

@test "a missing or malformed digest reference fails before cosign runs" {
  make_stub

  run run_sign "$MAIN_REF"
  assert_eq "no argument exits 2" "2" "$status"
  assert_eq "no argument prints the usage line" "$USAGE" "$output"

  run run_sign "$MAIN_REF" "$REF" "$REF"
  assert_eq "two arguments exit 2" "2" "$status"
  assert_eq "two arguments print the usage line" "$USAGE" "$output"

  # A step output that was never written expands to the empty string.
  run run_sign "$MAIN_REF" ""
  assert_eq "the empty string exits 2" "2" "$status"
  assert_eq "the empty string prints the usage line" "$USAGE" "$output"

  local bad
  for bad in "ghcr.io/c5c3/keystone-operator:latest" \
    "ghcr.io/c5c3/keystone-operator@sha256:abc" \
    "$REF " \
    "@sha256:${REF##*sha256:}"; do
    run run_sign "$MAIN_REF" "$bad"
    soft assert_eq "'$bad' exits 2" "2" "$status"
    soft assert_eq "'$bad' prints the usage line" "$USAGE" "$output"
  done

  assert_eq "cosign never ran" "" "$(stub_calls cosign)"
}

@test "a missing GITHUB_WORKFLOW_REF or a bad retry setting fails before cosign runs" {
  make_stub

  run run_sign - "$REF"
  assert_eq "an unset GITHUB_WORKFLOW_REF exits 2" "2" "$status"
  assert_contains "the error names GITHUB_WORKFLOW_REF" "$output" \
    "::error::GITHUB_WORKFLOW_REF is not set; it names the certificate identity the signature is verified against"

  run run_sign "" "$REF"
  assert_eq "an empty GITHUB_WORKFLOW_REF exits 2" "2" "$status"
  assert_contains "the error names GITHUB_WORKFLOW_REF" "$output" "GITHUB_WORKFLOW_REF"

  local setting
  for setting in COSIGN_ATTEMPTS=0 COSIGN_ATTEMPTS=abc COSIGN_DELAY=abc COSIGN_DELAY=-1; do
    export "${setting?}"
    run run_sign "$MAIN_REF" "$REF"
    unset "${setting%%=*}"
    soft assert_eq "$setting exits 2" "2" "$status"
    soft assert_contains "$setting is named in the error" "$output" \
      "::error::COSIGN_ATTEMPTS must be a positive integer and COSIGN_DELAY a non-negative one"
  done

  assert_eq "cosign never ran" "" "$(stub_calls cosign)"
}
