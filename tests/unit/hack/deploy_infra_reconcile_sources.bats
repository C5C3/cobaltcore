#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh `reconcile_helmrepository_sources` after the
# FluxInstance migration: instead of `flux reconcile source helm`, the
# bootstrap annotates each HelmRepository with reconcile.fluxcd.io/requestedAt
#
# Usage: bin/bats tests/unit/hack/deploy_infra_reconcile_sources.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# install_kubectl_stub <helmrepositories> <ocirepositories>
# Declares a stub `kubectl` that:
#   - on `kubectl get helmrepository ...` → prints the space-joined
#     <helmrepositories>
#   - on `kubectl get ocirepository ...`  → prints the space-joined
#     <ocirepositories>
# All other invocations exit 0 silently. The stub captures argv into the log
# in a fixed format so the test can assert on each annotate call.
# Beside the stub, bin/ links the real dirname and date: sourcing the script
# runs dirname, and the annotation value comes from date. Without dirname,
# Bash 5.2 still sourced the script (it accepts cd ""), while Bash 5.3 stops
# with "cd: null directory".
install_kubectl_stub() {
  local helm_repos="$1"
  local oci_repos="$2"

  stub_on kubectl '*'
  stub_on kubectl 'get ocirepository *' --out-raw "${oci_repos}"
  stub_on kubectl 'get helmrepository *' --out-raw "${helm_repos}"

  local dir="$STUB_DIR/bin"
  ln -sf "$(command -v dirname)" "$dir/dirname"
  ln -sf "$(command -v date)" "$dir/date"
}

# Source the script and call the function under test in a subshell with PATH
# pointing at the stub directory alone. Echoes combined stdout/stderr; returns
# the exit status.
run_reconcile() {
  (
    PATH="$STUB_DIR/bin"
    export PATH
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    reconcile_helmrepository_sources
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: happy path — annotate is invoked once per HelmRepository name
#
# ---------------------------------------------------------------------------
@test "reconcile_helmrepository_sources annotates each HelmRepository" {
  local tmp="$BATS_TEST_TMPDIR"

  KUBECTL_ANNOTATE_LOG="$tmp/annotate.log"

  install_kubectl_stub "bitnami fluxcd-community jetstack" ""

  run run_reconcile
  stub_calls_matching '^kubectl annotate (helmrepository|ocirepository)/' >"$KUBECTL_ANNOTATE_LOG"

  assert_eq "reconcile_helmrepository_sources exits 0 on happy path" "0" "$status"
  assert_contains "log line announces reconcile step" "$output" "Reconciling Flux chart sources..."

  local annotate_count
  annotate_count="$(wc -l <"$KUBECTL_ANNOTATE_LOG" | tr -d ' ')"
  assert_eq "kubectl annotate called once per HelmRepository (3 repos)" "3" "$annotate_count"

  assert_file_matches "annotate invoked for bitnami" \
    "$KUBECTL_ANNOTATE_LOG" "helmrepository/bitnami"
  assert_file_matches "annotate invoked for fluxcd-community" \
    "$KUBECTL_ANNOTATE_LOG" "helmrepository/fluxcd-community"
  assert_file_matches "annotate invoked for jetstack" \
    "$KUBECTL_ANNOTATE_LOG" "helmrepository/jetstack"

  assert_file_matches "annotate uses reconcile.fluxcd.io/requestedAt key" \
    "$KUBECTL_ANNOTATE_LOG" "reconcile.fluxcd.io/requestedAt="
  assert_file_matches "the requestedAt value is the timestamp date printed" \
    "$KUBECTL_ANNOTATE_LOG" "reconcile.fluxcd.io/requestedAt=[0-9]"
  # Pattern is "overwrite" (not "--overwrite") because grep would interpret
  # the leading "--" as end-of-options and assert_file_matches has no escape
  # hatch for that.
  assert_file_matches "annotate passes --overwrite" \
    "$KUBECTL_ANNOTATE_LOG" "overwrite"
  assert_file_matches "annotate scopes to flux-system namespace" \
    "$KUBECTL_ANNOTATE_LOG" "flux-system"
}

# ---------------------------------------------------------------------------
# Test 2: empty list — when no chart sources exist, no annotate is invoked
#
# ---------------------------------------------------------------------------
@test "reconcile_helmrepository_sources is a no-op when list is empty" {
  local tmp="$BATS_TEST_TMPDIR"

  KUBECTL_ANNOTATE_LOG="$tmp/annotate.log"

  install_kubectl_stub "" ""

  run run_reconcile
  stub_calls_matching '^kubectl annotate (helmrepository|ocirepository)/' >"$KUBECTL_ANNOTATE_LOG"

  assert_eq "reconcile_helmrepository_sources exits 0 with empty list" "0" "$status"
  assert_contains "log line announces reconcile step" "$output" "Reconciling Flux chart sources..."

  local annotate_count
  annotate_count="$(wc -l <"$KUBECTL_ANNOTATE_LOG" | tr -d ' ')"
  assert_eq "kubectl annotate not invoked when no chart sources exist" "0" "$annotate_count"
}

# ---------------------------------------------------------------------------
# Test 3: OCIRepository sources are nudged too.
#
# A chart pinned by artifact digest is an OCIRepository, not a HelmRepository —
# openbao-operator is the one such source in this stack, and it is hard-gated
# by wait_for_helmreleases. If the nudge enumerated HelmRepositories only, a
# failed first registry fetch would sit out the source's 1h interval while the
# release wait ran into its timeout.
# ---------------------------------------------------------------------------
@test "reconcile_helmrepository_sources annotates OCIRepository sources" {
  local tmp="$BATS_TEST_TMPDIR"

  KUBECTL_ANNOTATE_LOG="$tmp/annotate.log"

  install_kubectl_stub "bitnami jetstack" "openbao-operator"

  run run_reconcile
  stub_calls_matching '^kubectl annotate (helmrepository|ocirepository)/' >"$KUBECTL_ANNOTATE_LOG"

  assert_eq "reconcile_helmrepository_sources exits 0 with both source kinds" "0" "$status"

  local annotate_count
  annotate_count="$(wc -l <"$KUBECTL_ANNOTATE_LOG" | tr -d ' ')"
  assert_eq "kubectl annotate called once per source across both kinds" "3" "$annotate_count"

  assert_file_matches "annotate invoked for the openbao-operator OCIRepository" \
    "$KUBECTL_ANNOTATE_LOG" "ocirepository/openbao-operator"
  assert_file_matches "annotate still invoked for HelmRepositories" \
    "$KUBECTL_ANNOTATE_LOG" "helmrepository/bitnami"
}
