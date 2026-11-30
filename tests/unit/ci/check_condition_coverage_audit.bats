#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the check-condition-coverage audit on fixtures: the layers K1 to K6,
# the tokens and constants it explains without a finding, the exit status and
# the number of findings in its summary.
#
# The audit cds to the directory four levels above itself, so setup copies it
# into a temporary tree that holds one covered operator, alpha: its map and
# its reconcile_state.go set CacheReady through a constant and DataStoreReady
# as a literal, reconcile_state.go has a paired test, and docs/reference/alpha/
# names both types. The tests of K1 and K5 add StoreReady, which is a part of
# DataStoreReady, so only a comparison of whole names finds it missing. A test
# of a finding changes the tree and compares every [FAIL] line of the run, the
# summary included. Each tree keeps reconcile_state.go: without any such
# source, K1 runs a grep that has no file and reads stdin.
#
# The audit and its fixtures need Bash, awk, sed, grep and the coreutils.
# Left out are the [INFO] lines for a token of the docs that stands elsewhere
# in alpha's code or shortens the name of a type, and those for a reason or a
# Go helper in target-clusters.md. The [INFO] lines for a constant whose value
# is not found never print: the search for the value ends the audit first.
#
# Usage: bin/bats tests/unit/ci/check_condition_coverage_audit.bats

load '../../lib/bats/common'

AUDIT=".claude/skills/check-condition-coverage/scripts/audit-condition-coverage.sh"

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  PACKAGE="$TREE/operators/alpha/internal/controller"
  DOCS="$TREE/docs/reference"
  mkdir -p "$TREE/${AUDIT%/*}" "$PACKAGE" "$DOCS/alpha"
  cp "$PROJECT_ROOT/$AUDIT" "$TREE/$AUDIT"
  cat >"$PACKAGE/instrumentation.go" <<'EOF'
package controller

var subReconcilerConditionTypes = map[string]string{
	"cache": conditionTypeCacheReady,
	"store": "DataStoreReady",
}
EOF
  cat >"$PACKAGE/reconcile_state.go" <<'EOF'
package controller

const conditionTypeCacheReady = "CacheReady"

var cache = metav1.Condition{Type: conditionTypeCacheReady}
var store = metav1.Condition{Type: "DataStoreReady"}
EOF
  echo 'package controller' >"$PACKAGE/reconcile_state_test.go"
  echo 'The operator sets CacheReady and DataStoreReady.' >"$DOCS/alpha/conditions.md"
}

@test "a covered operator passes every check and exits 0" {
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "each check passes both condition types" \
    '[PASS] callsite literal DataStoreReady is registered in instrumentation map
[PASS] callsite const conditionTypeCacheReady ("CacheReady") is registered in instrumentation map
[PASS] const conditionTypeCacheReady defined once, referenced 3 times
[PASS] reconcile_state.go has paired test reconcile_state_test.go
[PASS] CacheReady documented
[PASS] DataStoreReady documented
[PASS] CacheReady (doc) is set somewhere in alpha code
[PASS] DataStoreReady (doc) is set somewhere in alpha code
[PASS] no condition-coverage findings' "$(grep '^\[PASS\]' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "a tree without an instrumentation.go is one finding and exits 1" {
  rm "$PACKAGE/instrumentation.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it prints nothing but the finding" \
    "[FAIL] no operators/*/internal/controller/instrumentation.go found" "$output"
}

@test "K1 fails on a literal type that the map lacks" {
  echo 'var other = metav1.Condition{Type: "StoreReady"}' >>"$PACKAGE/reconcile_state.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the literal is the only finding" \
    "[FAIL] callsite literal StoreReady is NOT in alpha instrumentation map — Prometheus condition_type will resolve to UNKNOWN
[FAIL] 1 condition-coverage finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K1 fails on a constant whose value the map lacks" {
  cat >>"$PACKAGE/reconcile_state.go" <<'EOF'
const conditionTypeStoreReady = "StoreReady"
var other = metav1.Condition{Type: conditionTypeStoreReady}
EOF
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the constant with its value is the only finding" \
    '[FAIL] callsite const conditionTypeStoreReady ("StoreReady") is NOT in alpha instrumentation map — Prometheus condition_type will resolve to UNKNOWN
[FAIL] 1 condition-coverage finding(s)' "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K1 exempts a constant whose value is the aggregate Ready" {
  cat >>"$PACKAGE/reconcile_state.go" <<'EOF'
const conditionTypeRotationReady = "Ready"
var rotation = metav1.Condition{Type: conditionTypeRotationReady}
EOF
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "an [INFO] line is all K1 says about the constant" \
    '[INFO] callsite const conditionTypeRotationReady resolves to the aggregate "Ready" — exempt from the map' \
    "$(grep 'callsite const conditionTypeRotationReady' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K1 ignores a literal in a _test.go file" {
  echo 'var domain = metav1.Condition{Type: "DomainReady"}' >>"$PACKAGE/reconcile_state_test.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the literal of reconcile_state.go is the only one it reads" \
    "[PASS] callsite literal DataStoreReady is registered in instrumentation map" \
    "$(grep 'callsite literal' <<<"$output")"
  assert_not_contains "the literal of the test is nowhere in the output" "$output" "DomainReady"
}

@test "K2 fails on a constant that is never defined" {
  echo 'var ghost = conditionTypeGhostReady' >>"$PACKAGE/reconcile_state.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the constant is the only finding" \
    "[FAIL] const conditionTypeGhostReady referenced but never defined
[FAIL] 1 condition-coverage finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K2 fails on a constant that is defined twice" {
  echo 'const conditionTypeCacheReady = "CacheReady"' >>"$PACKAGE/reconcile_state.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the constant is the only finding" \
    "[FAIL] const conditionTypeCacheReady defined 2 times — must be unique
[FAIL] 1 condition-coverage finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K2 reports an unused constant with exit 0" {
  cat >>"$PACKAGE/reconcile_state.go" <<'EOF'
const conditionTypeSpareReady = "SpareReady"
const conditionTypeUsedReady = "UsedReady"
var used = conditionTypeUsedReady
EOF
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "an [INFO] line names the constant, and one use makes the other one pass" \
    "[INFO] const conditionTypeSpareReady defined but referenced only 1 time(s) — potential dead code
[PASS] const conditionTypeUsedReady defined once, referenced 2 times" \
    "$(grep -E 'conditionType(Spare|Used)Ready' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K3 fails on a reconcile file without a paired test" {
  rm "$PACKAGE/reconcile_state_test.go"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the missing test is the only finding" \
    "[FAIL] alpha: reconcile_state.go has no paired test (expected reconcile_state_test.go)
[FAIL] 1 condition-coverage finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K4 fails on a type that the reference docs do not name" {
  echo 'The operator sets CacheReady.' >"$DOCS/alpha/conditions.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the undocumented type is the only finding" \
    "[FAIL] alpha: DataStoreReady set in code but absent from docs/reference/alpha/
[FAIL] 1 condition-coverage finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K4 and K5 skip an operator without reference docs with exit 0" {
  rm -r "$DOCS/alpha"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "both skips give their reason" \
    "[INFO] no reference docs for alpha (docs/reference/alpha/ missing) — skipping K4
[INFO] no reference docs for alpha — skipping K5" "$(grep 'no reference docs' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K5 fails on a type in the docs that no code sets" {
  echo 'It also sets StoreReady.' >>"$DOCS/alpha/conditions.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the stale type is the only finding" \
    "[FAIL] alpha: StoreReady (doc) is not set anywhere in code — stale documentation?
[FAIL] 1 condition-coverage finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

# K5 looks for a token in alpha's own package first, so all of them stand
# elsewhere. beta has no instrumentation.go, so the audit does not check it as
# an operator. One of its types is in its controller, the other in its API.
@test "K5 explains a reason, a Go helper and a type of another operator with exit 0" {
  mkdir -p "$TREE/internal/common/conditions" "$TREE/operators/beta/api/v1alpha1" \
    "$TREE/operators/beta/internal/controller"
  cat >"$TREE/internal/common/conditions/conditions.go" <<'EOF'
const ReasonClusterNotReady = "ClusterNotReady"

func IsStoreReady(name string) bool {
EOF
  echo 'const hostReadyType = "HostReady"' >"$TREE/operators/beta/internal/controller/host.go"
  echo 'const PeerReadyType = "PeerReady"' >"$TREE/operators/beta/api/v1alpha1/types.go"
  echo 'ClusterNotReady, IsStoreReady, HostReady and PeerReady are no types of alpha.' \
    >>"$DOCS/alpha/conditions.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the reason is explained" \
    "[INFO] ClusterNotReady (doc) is a condition *reason*, not a condition type — it belongs in the Reason column" \
    "$(grep 'ClusterNotReady (doc)' <<<"$output")"
  assert_eq "the Go helper is explained" \
    "[INFO] IsStoreReady (doc) is a Go helper function name, not a condition type" \
    "$(grep 'IsStoreReady (doc)' <<<"$output")"
  assert_eq "both types of the other operator are explained" \
    "[INFO] HostReady (doc) is set by another operator — cross-reference, confirm by hand
[INFO] PeerReady (doc) is set by another operator — cross-reference, confirm by hand" \
    "$(grep 'another operator' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K6 fails on a type in target-clusters.md that no operator sets" {
  echo 'The gate is StaleReady.' >"$DOCS/target-clusters.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the stale type is the only finding" \
    "[FAIL] target-clusters.md references StaleReady, which no operator sets — stale cross-cluster doc?
[FAIL] 1 condition-coverage finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "K6 passes a type in target-clusters.md that an operator or internal/common sets" {
  mkdir -p "$TREE/internal/common/gate"
  echo 'const gateReadyType = "GateReady"' >"$TREE/internal/common/gate/gate.go"
  echo 'The gates are DataStoreReady and GateReady.' >"$DOCS/target-clusters.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "both types pass" \
    "[PASS] DataStoreReady (target-clusters.md) is set by some operator
[PASS] GateReady (target-clusters.md) is set by some operator" \
    "$(grep 'set by some operator' <<<"$output")"
}

@test "K6 skips a tree without target-clusters.md with exit 0" {
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the skip gives its reason" \
    "[INFO] docs/reference/target-clusters.md missing — skipping K6" \
    "$(grep 'skipping K6' <<<"$output")"
}

@test "the summary counts two findings of different checks" {
  rm "$PACKAGE/reconcile_state_test.go"
  echo 'It also sets StaleReady.' >>"$DOCS/alpha/conditions.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "both findings and their number" \
    "[FAIL] alpha: reconcile_state.go has no paired test (expected reconcile_state_test.go)
[FAIL] alpha: StaleReady (doc) is not set anywhere in code — stale documentation?
[FAIL] 2 condition-coverage finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}
