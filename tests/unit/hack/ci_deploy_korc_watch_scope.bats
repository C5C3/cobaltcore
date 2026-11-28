#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the watch-scope guard of hack/ci-deploy-korc.sh, using git/kubectl
# stubs on PATH: once the controller Deployment is Available the script reads
# the manager container's args and
#   - fails with a ::error:: when any form of upstream's --namespace flag is
#     present (K-ORC would then ignore the ControlPlane namespaces);
#   - passes when the args carry no --namespace, including when an unrelated
#     flag merely contains the word (--metrics-namespace-label is not a scope).
#
# The pin gates and the clone are covered by the sibling
# ci_deploy_korc_commit_pin.bats and ci_deploy_korc_clone_auth.bats; the
# fixtures here pass them so every case reaches the guard.
#
# Usage: bin/bats tests/unit/hack/ci_deploy_korc_watch_scope.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_KORC_SH="$PROJECT_ROOT/hack/ci-deploy-korc.sh"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
  make_fixtures
  make_stubs
}

VALID_COMMIT="0123456789abcdef0123456789abcdef01234567"
VALID_TAG="commit-0123456"
VALID_DIGEST="sha256:$(printf 'a%.0s' {1..64})"

make_fixtures() {
  cat >"$TMP_DIR/source.yaml" <<EOF
apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata:
  name: k-orc
spec:
  ref:
    commit: ${VALID_COMMIT}
EOF

  cat >"$TMP_DIR/release.yaml" <<EOF
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: k-orc
spec:
  images:
    - name: controller
      newTag: ${VALID_TAG}
      digest: ${VALID_DIGEST}
EOF
}

make_stubs() {
  # git: the clone and the checkout succeed without touching the network.
  stub_on git '*'

  # kubectl: records its argv; a `get deployment` answers with the manager
  # args run_deploy declares, one per line, the way the jsonpath range renders
  # them. Every other call succeeds silently.
  stub_on kubectl '*'
}

# run_deploy <manager args, one per line>
run_deploy() {
  RC=0
  stub_calls_clear
  stub_on kubectl 'get deployment *' --out "$1"
  OUTPUT="$(
    KORC_SOURCE="$TMP_DIR/source.yaml" KORC_RELEASE="$TMP_DIR/release.yaml" \
      with_stubs bash "$DEPLOY_KORC_SH" 2>&1
  )" || RC=$?
  KUBECTL_CALLS="$(stub_calls_matching '^kubectl ')"
}

UPSTREAM_ARGS=$'--metrics-bind-address=:8443\n--leader-elect\n--health-probe-bind-address=:8081'

# ---------------------------------------------------------------------------
# Test 1: the upstream args pass
# ---------------------------------------------------------------------------
@test "the upstream manager args carry no --namespace and pass the guard" {
  run_deploy "$UPSTREAM_ARGS"
  assert_eq "deploy exits 0" "0" "$RC"
  assert_contains "the guard reads the manager args after the wait" "$KUBECTL_CALLS" \
    "kubectl get deployment orc-controller-manager -n orc-system"
  assert_contains "the success line names the scope" "$OUTPUT" "watching every namespace"
}

# ---------------------------------------------------------------------------
# Test 2: --namespace=<ns> fails
# ---------------------------------------------------------------------------
@test "--namespace=orc-system fails the deploy" {
  run_deploy "$UPSTREAM_ARGS"$'\n--namespace=orc-system'
  assert_nonzero_exit "deploy fails" "$RC"
  assert_contains "the error names the flag and the reason" "$OUTPUT" \
    "::error::The K-ORC manager in orc-system carries a --namespace flag"
  assert_contains "the error prints the offending args" "$OUTPUT" "  --namespace=orc-system"
}

# ---------------------------------------------------------------------------
# Test 3: the two-token form "--namespace <ns>" fails too
# ---------------------------------------------------------------------------
@test "the two-token form --namespace openstack fails the deploy" {
  run_deploy "$UPSTREAM_ARGS"$'\n--namespace\nopenstack'
  assert_nonzero_exit "deploy fails" "$RC"
  assert_contains "the error names the flag" "$OUTPUT" "carries a --namespace flag"
}

# ---------------------------------------------------------------------------
# Test 4: a flag that merely contains the word is not a scope restriction
# ---------------------------------------------------------------------------
@test "a flag that only contains 'namespace' passes the guard" {
  run_deploy "$UPSTREAM_ARGS"$'\n--metrics-namespace-label=team'
  assert_eq "deploy exits 0" "0" "$RC"
}
