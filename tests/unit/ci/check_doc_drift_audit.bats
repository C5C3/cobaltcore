#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the check-doc-drift audit on fixtures: the layers D1 to D3, the two
# inventories, the exit status and the number of findings in its summary.
#
# The audit cds to the directory four levels above itself, so setup copies it
# into a temporary tree whose docs match it: a Makefile that names the
# operator modules alpha and beta, a heading in docs/reference/ for the one
# reconcile function of alpha, a README.md that names deploy/bases/, and one
# file among the Flux releases below that directory. docs/guide.md is empty
# until a test writes it. A test of a finding changes the tree and compares
# every [FAIL] line of the run, the summary included.
#
# The audit and its fixtures need Bash, sed, grep, diff, find and the
# coreutils. Left out is the limit of 20 lines of the numeric claims.
#
# Usage: bin/bats tests/unit/ci/check_doc_drift_audit.bats

load '../../lib/bats/common'

AUDIT=".claude/skills/check-doc-drift/scripts/audit-doc-drift.sh"

setup() {
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/${AUDIT%/*}" "$TREE/operators/alpha/internal/controller" "$TREE/operators/beta" \
    "$TREE/docs/reference" "$TREE/deploy/bases/operators/releases"
  cp "$PROJECT_ROOT/$AUDIT" "$TREE/$AUDIT"
  echo 'OPERATORS ?= beta alpha' >"$TREE/Makefile"
  : >"$TREE/operators/alpha/go.mod"
  : >"$TREE/operators/beta/go.mod"
  echo 'func (r *Reconciler) reconcileState(ctx context.Context) error {' \
    >"$TREE/operators/alpha/internal/controller/reconcile_state.go"
  echo '### reconcileState' >"$TREE/docs/reference/alpha.md"
  : >"$TREE/docs/guide.md"
  echo 'The manifests are under deploy/bases/.' >"$TREE/README.md"
  : >"$TREE/deploy/bases/operators/releases/cert-manager.yaml"
}

@test "a matching tree passes every check and exits 0" {
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "each check passes" \
    "[PASS] Makefile OPERATORS default matches operator modules (alpha, beta)
[PASS] docs/reference/alpha.md: ### reconcileState resolves to a Go function
[PASS] doc reference deploy/bases/ exists on disk
[PASS] no documentation-drift findings" "$(grep '^\[PASS\]' <<<"$output")"
  assert_eq "it counts the headings and lists the Flux release" \
    "[INFO] reconcile headings checked: 1
[INFO] flux release: cert-manager" "$(grep '^\[INFO\]' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "D1 fails on an operator module that the Makefile lacks" {
  mkdir "$TREE/operators/gamma"
  : >"$TREE/operators/gamma/go.mod"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "both lists are in the only finding" \
    "[FAIL] OPERATORS drift — Makefile: alpha,beta vs filesystem: alpha,beta,gamma
[FAIL] 1 documentation-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "D1 ignores a directory without a go.mod" {
  mkdir "$TREE/operators/shared"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the two modules are all D1 compares" \
    "[PASS] Makefile OPERATORS default matches operator modules (alpha, beta)" \
    "$(grep '^\[PASS\] Makefile' <<<"$output")"
}

# The Go file names the function in a comment and holds one whose name starts
# with the same letters. Neither is the function of the heading.
@test "D2 fails on a reconcile heading without a Go function" {
  echo '### reconcileGone' >>"$TREE/docs/reference/alpha.md"
  cat >>"$TREE/operators/alpha/internal/controller/reconcile_state.go" <<'EOF'
// reconcileGoneSoon(ctx) replaces reconcileGone(ctx).
func (r *Reconciler) reconcileGoneSoon(ctx context.Context) error {
EOF
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the heading is the only finding" \
    "[FAIL] docs/reference/alpha.md: ### reconcileGone has no matching func under operators/*/internal/controller/ — renamed/removed?
[FAIL] 1 documentation-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "D3 fails on a page that names a missing directory of deploy/" {
  echo 'The old manifests were under deploy/gone/.' >"$TREE/docs/guide.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the directory is the only finding" \
    "[FAIL] doc reference deploy/gone/ has no matching directory under deploy/
[FAIL] 1 documentation-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "D3 ignores the same text under docs/.vitepress/" {
  mkdir "$TREE/docs/.vitepress"
  echo 'The old manifests were under deploy/gone/.' >"$TREE/docs/.vitepress/page.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the directory that README.md names is the only one D3 checks" \
    "[PASS] doc reference deploy/bases/ exists on disk" "$(grep 'doc reference' <<<"$output")"
}

# README.md still names deploy/bases/, which D3 would report as missing.
@test "D3 checks nothing in a tree without deploy/" {
  rm -r "$TREE/deploy"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "nothing but an empty line parts the header of D3 from the next one" \
    "=== D3: deploy/<component>/ references in docs/ and README.md exist ===

=== Inventory — numeric claims in docs (review aid) ===" \
    "$(sed -n '/^=== D3/,/^=== Inventory/p' <<<"$output")"
  assert_eq "the run ends without a finding" "[PASS] no documentation-drift findings" \
    "${lines[${#lines[@]} - 1]}"
}

@test "the inventory lists a numeric claim with its place, but no product name" {
  printf '%s\n' 'The CR reports 11 sub-conditions.' 'The c5c3-operator sets them.' >"$TREE/docs/guide.md"
  mkdir "$TREE/docs/.vitepress"
  cp "$TREE/docs/guide.md" "$TREE/docs/.vitepress/page.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the claim is the only line of the inventory" \
    "docs/guide.md:1:The CR reports 11 sub-conditions." "$(grep '^docs/' <<<"$output")"
}

@test "the summary counts three findings of different checks" {
  echo 'OPERATORS ?= alpha' >"$TREE/Makefile"
  echo '### reconcileGone' >>"$TREE/docs/reference/alpha.md"
  echo 'The old manifests were under deploy/gone/.' >"$TREE/docs/guide.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the three findings and their number" \
    "[FAIL] OPERATORS drift — Makefile: alpha vs filesystem: alpha,beta
[FAIL] docs/reference/alpha.md: ### reconcileGone has no matching func under operators/*/internal/controller/ — renamed/removed?
[FAIL] doc reference deploy/gone/ has no matching directory under deploy/
[FAIL] 3 documentation-drift finding(s)" "$(grep '^\[FAIL\]' <<<"$output")"
}
