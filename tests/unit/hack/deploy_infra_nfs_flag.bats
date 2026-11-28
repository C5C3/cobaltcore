#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh gates the NFS storage stack behind WITH_NFS, in
# both modes: the host-side nfs/nfsv4 module load of the kind mode, the
# overlay apply (deploy/overlays/kind/nfs in kind mode, the overlay's nfs/ under
# EXTERNAL_CLUSTER=true) with its rollout wait on the nfs-server Deployment,
# and the csi-driver-nfs HelmRelease wait. The default Quick Start must install
# none of it, and a typo like WITH_NFS=yes must take the skip branch at all
# three install gates; the other two strict comparisons are the external-mode
# preflight refusal and the CSIDriver check of check_external_cluster. The
# external mode's preflight, that check and its nfs-client-modules gate are
# pinned in tests/unit/hack/deploy_infra_external_cluster.bats.
#
# It also pins the loader half: load_nfs_kernel_modules delegates to the shared
# load_host_kernel_modules with the two module names, and that loader keeps
# its best-effort posture (it warns and returns 0 on every host condition), so
# the rollout wait is what actually fails a broken install.
#
# Strategy: hybrid. Source the script in a subshell (the
# `BASH_SOURCE[0] == ${0}` guard at the bottom of deploy-infra.sh keeps main()
# from auto-running) to read the resolved flag default and to drive
# load_host_kernel_modules against shell functions that shadow uname, id, sudo,
# modprobe and apt-get; grep the script source for the five strict gates, the
# gate-before-action order, and the delegation line.
#
# Usage: bin/bats tests/unit/hack/deploy_infra_nfs_flag.bats

load '../../lib/bats/common'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"
SETUP_ACTION="$PROJECT_ROOT/.github/actions/setup-e2e-infra/action.yaml"

# The purpose string load_nfs_kernel_modules hands the shared loader. Kept in
# one place so the delegation-line assertion and the loader drives agree.
NFS_PURPOSE='NFS client (nfs and nfsv4 for the csi-driver-nfs node plugin)'

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# resolve_with_nfs [env_var=value...]
# Sources deploy-infra.sh in a subshell with the supplied env overrides and
# echoes the resolved value of WITH_NFS after the configuration block runs.
resolve_with_nfs() {
  (
    # Apply each env override in the subshell before sourcing.
    for assignment in "$@"; do
      export "${assignment?}"
    done
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    printf '%s' "${WITH_NFS}"
  )
}

# run_loader SHIMS ARG...
# Sources deploy-infra.sh in a subshell, evaluates SHIMS (a snippet of function
# definitions that shadow the host commands the loader calls) and invokes
# load_host_kernel_modules with ARG.... Echoes combined stdout/stderr; returns
# the loader's exit status, which is also the subshell's because the call is
# its last command.
run_loader() {
  local shims="$1"
  shift
  (
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    eval "$shims"
    load_host_kernel_modules "$@"
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: WITH_NFS defaults to false
# The Quick Start must install neither the server nor the mounter, and must
# not modprobe anything on a developer's host.
# ---------------------------------------------------------------------------
@test "WITH_NFS defaults to false" {
  local resolved
  resolved="$(unset WITH_NFS; resolve_with_nfs)"
  assert_eq "WITH_NFS defaults to false" "false" "$resolved"
}

# ---------------------------------------------------------------------------
# Test 2: explicit WITH_NFS=true
# ---------------------------------------------------------------------------
@test "WITH_NFS=true is preserved" {
  local resolved
  resolved="$(resolve_with_nfs WITH_NFS=true)"
  assert_eq "WITH_NFS=true is preserved" "true" "$resolved"
}

# ---------------------------------------------------------------------------
# Test 3: explicit WITH_NFS=false
# ---------------------------------------------------------------------------
@test "WITH_NFS=false is preserved" {
  local resolved
  resolved="$(resolve_with_nfs WITH_NFS=false)"
  assert_eq "WITH_NFS=false is preserved" "false" "$resolved"
}

# ---------------------------------------------------------------------------
# Test 4: defensive non-true value
# A typo like WITH_NFS=yes must not install anything, because every gate site
# uses the strict `== "true"` comparison. Assert the value passes through
# verbatim AND that all five gate sites are exact-match.
# ---------------------------------------------------------------------------
@test "WITH_NFS=yes passes through but does not trigger install" {
  local resolved
  resolved="$(resolve_with_nfs WITH_NFS=yes)"
  assert_eq "WITH_NFS=yes is preserved verbatim" "yes" "$resolved"

  local gate_count
  gate_count="$(grep -cE '"\$\{WITH_NFS\}" == "true"' "$DEPLOY_INFRA_SH" || true)"
  assert_eq "deploy-infra.sh has exactly 5 strict WITH_NFS==true gates" "5" "$gate_count"
}

# ---------------------------------------------------------------------------
# Test 5: the configuration banner reports the flag
# The banner is the one place an operator sees which opt-ins a run resolved to.
# ---------------------------------------------------------------------------
@test "the configuration banner reports WITH_NFS" {
  assert_file_matches "the banner has an NFS storage stack line" \
    "$DEPLOY_INFRA_SH" 'NFS storage stack'

  assert_file_matches "the banner names the variable that turns it on" \
    "$DEPLOY_INFRA_SH" 'set WITH_NFS=true'
}

# ---------------------------------------------------------------------------
# Test 6: the module load is gated
# load_nfs_kernel_modules must only run when WITH_NFS=true, so the default
# Quick Start needs neither sudo nor modprobe access.
# ---------------------------------------------------------------------------
@test "load_nfs_kernel_modules call is gated by WITH_NFS" {
  # Match the call site, not the function definition: the call carries no
  # arguments and is indented inside main().
  local call_line gate_line
  call_line="$(grep -nE '^[[:space:]]+load_nfs_kernel_modules$' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  gate_line="$(grep -n '"${WITH_NFS}" == "true"' "$DEPLOY_INFRA_SH" | awk -F: -v target="${call_line:-0}" '$1 < target { last = $1 } END { print last }')"

  assert_not_empty "load_nfs_kernel_modules call site is found" "$call_line"
  assert_not_empty "WITH_NFS gate precedes the kernel-module load" "$gate_line"
}

# ---------------------------------------------------------------------------
# Test 7: the overlay apply is gated
# The one kustomize apply of ${OVERLAY_ROOT}/nfs, deploy/overlays/kind/nfs in kind mode
# and the overlay's nfs/ under EXTERNAL_CLUSTER=true, must live inside the
# WITH_NFS gate.
# ---------------------------------------------------------------------------
@test "the NFS overlay apply (deploy/overlays/kind/nfs, or the overlay's nfs/ under EXTERNAL_CLUSTER=true) is gated by WITH_NFS" {
  local apply_line gate_line
  apply_line="$(grep -n 'kubectl apply -k "${OVERLAY_ROOT}/nfs"' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  gate_line="$(grep -n '"${WITH_NFS}" == "true"' "$DEPLOY_INFRA_SH" | awk -F: -v target="${apply_line:-0}" '$1 < target { last = $1 } END { print last }')"

  assert_not_empty "kustomize apply line for the NFS overlay is found" "$apply_line"
  assert_not_empty "WITH_NFS gate precedes the kustomize apply" "$gate_line"
}

# ---------------------------------------------------------------------------
# Test 8: the rollout wait follows the apply and fails the run
# A server whose prepare-exports or Ganesha exits never becomes ready.
# Applying the overlay and walking on would hand the Cinder suites a share
# nothing serves, so the wait aborts deploy-infra.
# ---------------------------------------------------------------------------
@test "the nfs-server rollout wait follows the overlay apply" {
  local apply_line guard_line
  apply_line="$(grep -n 'kubectl apply -k "${OVERLAY_ROOT}/nfs"' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  guard_line="$(grep -n 'kubectl rollout status deployment/nfs-server -n openstack' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"

  assert_not_empty "the rollout wait on nfs-server is found" "$guard_line"
  assert_gte "the rollout wait follows the apply" "${guard_line:-0}" "$((${apply_line:-0} + 1))"

  assert_file_matches "a failed rollout is reported as an error" \
    "$DEPLOY_INFRA_SH" 'ERROR: the NFS server did not roll out'
}

# ---------------------------------------------------------------------------
# Test 8b: a pre-Ephemeral CSIDriver is dropped before the overlay is applied
#
# `CSIDriver.spec.volumeLifecycleModes` is immutable, so the object a cluster
# created before `feature.enableInlineVolume` carries cannot be patched to the
# two-mode list the chart now renders. On every reused cluster (a second
# WITH_NFS=true run, or a runner keeping a warm cluster with
# SKIP_KIND_CREATE=true) the helm-controller would burn its remediation
# retries on a rejected patch and the csi-driver-nfs wait further down would
# time out. Drop-then-apply is what keeps the upgrade from being attempted at
# all, so the ORDER is the contract: a drop after the apply is too late.
#
# The guard has to read the live modes, not delete unconditionally: a cluster
# whose driver already lists Ephemeral must keep it, or every run would
# deregister the driver the mounted suites depend on.
# ---------------------------------------------------------------------------
@test "a CSIDriver without the Ephemeral mode is deleted before the apply" {
  assert_file_matches "the modes of the live CSIDriver are read" \
    "$DEPLOY_INFRA_SH" 'jsonpath={.spec.volumeLifecycleModes}'

  assert_file_contains_fixed "the drop is guarded on the Ephemeral mode" \
    "$DEPLOY_INFRA_SH" 'if [[ "${nfs_lifecycle_modes}" != *Ephemeral* ]]; then'

  # The probe keeps kubectl's error instead of discarding it, so only a
  # definite NotFound takes the skip branch. A connection refused while the
  # API server settles, an RBAC denial on the cluster-scoped read or a TLS
  # handshake timeout must abort — skipping the guard there walks into the
  # rejected upgrade it exists to prevent, with nothing in the log saying so.
  assert_file_contains_fixed "the probe keeps kubectl's error text" \
    "$DEPLOY_INFRA_SH" "-o 'jsonpath={.spec.volumeLifecycleModes}' 2>&1)\" || nfs_probe_rc=\$?"

  assert_file_contains_fixed "only a NotFound is read as absence" \
    "$DEPLOY_INFRA_SH" 'elif ! grep -qi "not found" <<<"${nfs_lifecycle_modes}"; then'

  assert_file_matches "an unreadable CSIDriver aborts the run" \
    "$DEPLOY_INFRA_SH" 'ERROR: cannot read CSIDriver/nfs.csi.k8s.io'

  # The read and the delete are two calls. A helm-controller remediation
  # rollback dropping the object in between must not abort a run that is
  # mid-Step-3 over an object that reached the wanted state on its own.
  assert_file_contains_fixed "the drop tolerates losing the race" \
    "$DEPLOY_INFRA_SH" 'kubectl delete csidriver nfs.csi.k8s.io --ignore-not-found'

  local delete_line apply_line gate_line
  delete_line="$(grep -n 'kubectl delete csidriver nfs.csi.k8s.io' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  apply_line="$(grep -n 'kubectl apply -k "${OVERLAY_ROOT}/nfs"' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"

  assert_not_empty "the CSIDriver delete is found" "$delete_line"
  assert_not_empty "the NFS overlay apply is found" "$apply_line"
  assert_gte "the delete precedes the overlay apply" \
    "$((${apply_line:-0}))" "$((${delete_line:-0} + 1))"

  # Inside the WITH_NFS gate, so a default Quick Start touches no CSIDriver.
  gate_line="$(grep -n '"${WITH_NFS}" == "true"' "$DEPLOY_INFRA_SH" | awk -F: -v target="${delete_line:-0}" '$1 < target { last = $1 } END { print last }')"
  assert_not_empty "WITH_NFS gate precedes the CSIDriver delete" "$gate_line"
}

# ---------------------------------------------------------------------------
# Test 8c: a dropped CSIDriver is forced back before the run walks on
#
# Deleting a cluster-scoped object the chart owns only works if the chart
# actually re-installs it. The overlay apply does not guarantee that: on the
# cluster that needs the drop most — one that already ran this overlay, had its
# upgrade rejected on the immutable field and burned all three
# `upgrade.remediation.retries` — the applied HelmRelease equals the live one,
# so no generation is bumped, `spec.driftDetection` is unset, and
# helm-controller does not retry an exhausted upgrade on its interval. The run
# would leave the cluster with NO NFS CSI driver at all, which Test 8d below is
# the second half of.
#
# Three things are pinned here: the forced reconcile (the annotation triple behind
# `flux reconcile helmrelease --force --reset`), a hard gate on the object
# itself, and an assertion on the mode it came back with. wait_for_helmreleases
# only polls Ready=True on csi-driver-nfs, which says nothing about the deleted
# object; and `kubectl wait --for=create` says nothing about
# `spec.volumeLifecycleModes`, the one field the guard is about. All of it runs
# only when the driver is actually absent, so a fresh cluster is untouched.
# ---------------------------------------------------------------------------
@test "a dropped CSIDriver is forced back before the run continues" {
  assert_file_contains_fixed "the recreate path runs only when the driver is absent" \
    "$DEPLOY_INFRA_SH" 'if [[ "${nfs_csidriver_absent}" == "true" ]]; then'

  # forceAt re-runs a release helm considers unchanged, resetAt clears the
  # burned retries; both only take effect carrying the requestedAt value, so
  # all three must be written with the same one.
  local annotation
  for annotation in requestedAt forceAt resetAt; do
    soft assert_file_contains_fixed "the reconcile request carries ${annotation}" \
      "$DEPLOY_INFRA_SH" "\"reconcile.fluxcd.io/${annotation}=\${nfs_reconcile_at}\""
  done

  local apply_line annotate_line wait_line
  apply_line="$(grep -n 'kubectl apply -k "${OVERLAY_ROOT}/nfs"' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  annotate_line="$(grep -n 'reconcile.fluxcd.io/forceAt=' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  wait_line="$(grep -n 'kubectl wait --for=create csidriver/nfs.csi.k8s.io' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"

  assert_not_empty "the forced csi-driver-nfs reconcile is found" "$annotate_line"
  assert_not_empty "the CSIDriver existence gate is found" "$wait_line"
  assert_gte "the forced reconcile follows the overlay apply" \
    "${annotate_line:-0}" "$((${apply_line:-0} + 1))"
  assert_gte "the existence gate follows the forced reconcile" \
    "${wait_line:-0}" "$((${annotate_line:-0} + 1))"

  assert_file_matches "a driver the chart never brings back fails the run" \
    "$DEPLOY_INFRA_SH" 'the cluster now has no NFS CSI driver'

  # `--for=create` is satisfied by any object of that name. The cluster that
  # reaches this gate is by construction one whose csi-driver-nfs release is
  # remediating, and the release leaves `upgrade.remediation.strategy` at its
  # rollback default: a rollback racing the delete re-applies the previous
  # manifest, whose CSIDriver is the PRE-Ephemeral one, and the forced upgrade
  # is rejected on the immutable field all over again. Without a mode assertion
  # the run logs a green line over a driver that cannot serve an inline volume.
  # The read-back is the last modes read of the script; Step 1 and the probe
  # before the apply read them earlier.
  local modes_line
  modes_line="$(grep -n "jsonpath={.spec.volumeLifecycleModes}" "$DEPLOY_INFRA_SH" | tail -1 | cut -d: -f1)"
  assert_not_empty "the recreated CSIDriver's modes are read back" "$modes_line"
  assert_gte "the mode read-back follows the existence gate" \
    "${modes_line:-0}" "$((${wait_line:-0} + 1))"

  assert_file_matches "a pre-Ephemeral recreate fails the run" \
    "$DEPLOY_INFRA_SH" 'came back WITHOUT the Ephemeral lifecycle mode'

  assert_file_matches "the success line names the mode that was verified" \
    "$DEPLOY_INFRA_SH" 'recreated by csi-driver-nfs with the Ephemeral lifecycle mode'
}

# ---------------------------------------------------------------------------
# Test 8d: a cluster an aborted run left driverless is healed on the next run
#
# The drop and the forced reconcile are two calls with an unguarded
# `kubectl apply -k` and an arbitrary amount of wall-clock between them. A run
# that dies in that window (failed apply under `set -e`, cancelled job, a
# self-hosted runner that went away) leaves the cluster with NO NFS CSI driver.
# Gating the recreate on a shell variable alone would make every later run read
# the NotFound as "fresh cluster, nothing to do" and stay a byte-identical
# no-op over an exhausted HelmRelease that helm-controller never retries — the
# exact outcome the recreate gate exists to prevent, made permanent.
#
# The signal that tells the two NotFound clusters apart is the HelmRelease: a
# fresh cluster has none yet, a driverless one already carries it.
# ---------------------------------------------------------------------------
@test "a NotFound over an installed release re-enters the recreate path" {
  assert_file_contains_fixed "the NotFound branch probes the HelmRelease" \
    "$DEPLOY_INFRA_SH" 'elif kubectl get helmrelease csi-driver-nfs -n kube-system &>/dev/null; then'

  # Both branches must feed the same gate, or the healing path stops at a log
  # line.
  local flag_sets
  flag_sets="$(grep -cE '^[[:space:]]+nfs_csidriver_absent=true$' "$DEPLOY_INFRA_SH" || true)"
  assert_eq "both absence branches set the recreate flag" "2" "$flag_sets"

  assert_file_matches "the healed cluster is named in the log" \
    "$DEPLOY_INFRA_SH" 'an earlier run dropped it without getting it back'

  # The probe belongs BEFORE the overlay apply: after it, every cluster carries
  # the HelmRelease and a fresh one would be dragged into the wait too.
  local probe_line apply_line
  probe_line="$(grep -n 'kubectl get helmrelease csi-driver-nfs -n kube-system' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  apply_line="$(grep -n 'kubectl apply -k "${OVERLAY_ROOT}/nfs"' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  assert_not_empty "the HelmRelease probe is found" "$probe_line"
  assert_gte "the overlay apply follows the HelmRelease probe" \
    "${apply_line:-0}" "$((${probe_line:-0} + 1))"
}

# ---------------------------------------------------------------------------
# Test 8e: a failed nfs-server rollout names the two container logs
# The server loads no module in either mode, so one error serves both: it
# names the logs of prepare-exports and of the server, and no EXTERNAL_CLUSTER
# test sits between the rollout wait and the exit.
# ---------------------------------------------------------------------------
@test "a failed nfs-server rollout logs one error in both modes and exits 1" {
  local branch
  branch="$(grep -A3 'kubectl rollout status deployment/nfs-server -n openstack' "$DEPLOY_INFRA_SH" | sed 's/^[[:space:]]*//')"
  assert_eq "the rollout wait logs the one error and exits 1" \
    "$(printf '%s\n' \
      'if ! kubectl rollout status deployment/nfs-server -n openstack --timeout="${POD_TIMEOUT}s"; then' \
      "log \"ERROR: the NFS server did not roll out. Read 'kubectl logs -n openstack deployment/nfs-server -c prepare-exports' and 'kubectl logs -n openstack deployment/nfs-server -c nfs-server'.\"" \
      'exit 1' \
      'fi')" \
    "$branch"
}

# ---------------------------------------------------------------------------
# Test 9: csi-driver-nfs is appended dynamically to the helm-release wait list
# Waiting for it unconditionally would hang every default run, since the
# HelmRelease only exists once the overlay is applied.
# ---------------------------------------------------------------------------
@test "csi-driver-nfs is appended dynamically to the helm-release wait list" {
  assert_file_matches \
    "helm_releases array keeps the base releases in the documented order" \
    "$DEPLOY_INFRA_SH" \
    'helm_releases=(prometheus-operator-crds shared-services/openbao mariadb-operator-crds mariadb-operator external-secrets memcached-operator envoy-gateway garage-operator openbao-operator)'

  assert_file_not_matches \
    "the base helm_releases array does not hard-code csi-driver-nfs" \
    "$DEPLOY_INFRA_SH" \
    'helm_releases=(prometheus-operator-crds.*csi-driver-nfs'

  assert_file_matches \
    "csi-driver-nfs is appended to the wait list" \
    "$DEPLOY_INFRA_SH" \
    'helm_releases+=(csi-driver-nfs)'

  local append_line gate_line
  append_line="$(grep -n 'helm_releases+=(csi-driver-nfs)' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  gate_line="$(grep -n '"${WITH_NFS}" == "true"' "$DEPLOY_INFRA_SH" | awk -F: -v target="${append_line:-0}" '$1 < target { last = $1 } END { print last }')"

  assert_not_empty "WITH_NFS gate precedes the csi-driver-nfs append" "$gate_line"
}

# ---------------------------------------------------------------------------
# Test 10: the entry point delegates to the shared loader
# The module list lives in the named wrapper; the loader takes it as arguments.
# Pin the call line so a future edit cannot drop a module or re-fork the
# implementation.
# ---------------------------------------------------------------------------
@test "load_nfs_kernel_modules delegates to load_host_kernel_modules" {
  assert_file_contains_fixed \
    "load_nfs_kernel_modules asks for nfs and nfsv4 alone" \
    "$DEPLOY_INFRA_SH" \
    "load_host_kernel_modules \"${NFS_PURPOSE}\" nfs nfsv4"
}

# ---------------------------------------------------------------------------
# Test 10b: the external-mode refusal names what the kind overlay needs
# Under EXTERNAL_CLUSTER=true the script loads no module on the host, and the
# kind overlay's clients need nfs and nfsv4 on every node; its server needs
# none. tests/unit/hack/deploy_infra_external_cluster.bats drives the
# refusal itself.
# ---------------------------------------------------------------------------
@test "the external-mode refusal of deploy/overlays/kind/nfs names the client modules" {
  assert_file_contains_fixed \
    "the refusal says the clients need nfs and nfsv4 on every node" \
    "$DEPLOY_INFRA_SH" \
    "deploy/overlays/kind/nfs is not applied to an external cluster: its clients need the nfs and nfsv4 modules on every node, which this mode does not load."
}

# ---------------------------------------------------------------------------
# Test 11: a non-Linux host is skipped, not failed
# macOS developers run kind in a Linux VM whose kernel the script cannot reach.
# ---------------------------------------------------------------------------
@test "the NFS module load skips a non-Linux host" {
  run run_loader 'uname() { echo Darwin; }' "$NFS_PURPOSE" nfs nfsv4

  assert_eq "the loader returns 0 on a non-Linux host" "0" "$status"
  assert_contains "the skip is logged" "$output" "Non-Linux host"
  assert_not_contains "no module load is attempted" "$output" "Loading kernel modules"
}

# ---------------------------------------------------------------------------
# Test 12: no root and no passwordless sudo warns and continues
# deploy-infra runs the loader under `set -e`, so a return of 1 here would
# abort a run that the rollout wait is meant to judge.
# ---------------------------------------------------------------------------
@test "the NFS module load warns when it cannot become root" {
  run run_loader 'uname() { echo Linux; }; id() { echo 1000; }; sudo() { return 1; }' "$NFS_PURPOSE" nfs nfsv4

  assert_eq "the loader returns 0 without root" "0" "$status"
  assert_contains "the missing privileges are logged" \
    "$output" "WARNING: not root and no passwordless sudo"
  assert_contains "the warning names the NFS purpose" "$output" "NFS client"
}

# ---------------------------------------------------------------------------
# Test 13: a failing modprobe warns and continues
# Fake module names keep the check host-independent: `nfs` is already loaded on
# plenty of Linux runners, and the loader short-circuits on /sys/module/${mod},
# so a real name would prove nothing. Test 10 pins the real names.
# ---------------------------------------------------------------------------
@test "the NFS module load survives a failing modprobe" {
  run run_loader 'uname() { echo Linux; }; id() { echo 0; }; modprobe() { return 1; }; apt-get() { return 1; }' \
    "$NFS_PURPOSE" cobaltcore_fake_nfsd cobaltcore_fake_nfsv4

  assert_eq "the loader returns 0 after a failed modprobe" "0" "$status"
  assert_contains "the first failed module is named" "$output" "modprobe cobaltcore_fake_nfsd failed"
  assert_contains "the second failed module is named" "$output" "modprobe cobaltcore_fake_nfsv4 failed"
  assert_contains "the failure is reported as a warning" "$output" "WARNING"
}

# ---------------------------------------------------------------------------
# Test 14: production-caller contract — the NFS apply mirrors a self-contained
# overlay and works under kubectl's embedded kustomize.
#
# kubectl apply -k uses the embedded kustomize, which does NOT expose
# --load-restrictor (kubernetes/kubectl#948). Both halves are pinned here:
#
#   (a) deploy-infra.sh's NFS apply line uses plain `kubectl apply -k` (no
#       `--load-restrictor`, no pipe through `kustomize build` to
#       `kubectl apply -f -`); and
#   (b) deploy/overlays/kind/nfs/kustomization.yaml has zero parent raw-file imports.
#       Both environments import the shared directory base
#       (../../../bases/nfs), which LoadRestrictionsRootOnly allows; a file
#       reference outside the root would not be.
#       tests/unit/deploy/metal_stack_nfs_test.sh pins that resource list and
#       renders it under the default restrictor.
#
# Either half changing must update the other.
# ---------------------------------------------------------------------------
@test "production caller and NFS overlay agree on the no-load-restrictor contract" {
  # (a) The apply line is the bare kubectl form — no pipe, no flag.
  local raw
  raw="$(grep -E 'kubectl apply -k "\$\{OVERLAY_ROOT\}/nfs"' "$DEPLOY_INFRA_SH" | head -1)"
  assert_not_empty "deploy-infra.sh has the NFS kubectl apply line" "$raw"

  if grep -q -- '--load-restrictor' <<<"$raw"; then
    fail "deploy-infra.sh's NFS apply line passes --load-restrictor (kubectl's embedded kustomize does not accept it; switch to a 'kustomize build | kubectl apply -f -' pipeline if you really need that flag)"
  else
    check_passed "NFS apply line uses no --load-restrictor flag"
  fi

  # Reject the covert pipeline form too: piping `kustomize build` into
  # `kubectl apply -f -` re-introduces the standalone-kustomize dependency
  # without updating install-test-deps.
  if grep -E 'kustomize build.*\| *kubectl apply -f -' "$DEPLOY_INFRA_SH" >/dev/null 2>&1; then
    fail "deploy-infra.sh pipes kustomize build into kubectl apply (introduces undeclared kustomize CLI dependency; remove or wire kustomize into install-test-deps)"
  else
    check_passed "deploy-infra.sh does not pipe kustomize build into kubectl apply"
  fi

  # (b) The overlay must have zero parent-directory raw-file imports while
  # directory bases remain allowed by LoadRestrictionsRootOnly.
  local kust="$PROJECT_ROOT/deploy/overlays/kind/nfs/kustomization.yaml"
  if [[ ! -f "$kust" ]]; then
    fail "$kust does not exist"
  fi

  local parent_refs
  parent_refs="$( { grep -E '^[[:space:]]*-[[:space:]]+\.\./.*\.(ya?ml|json)[[:space:]]*$' "$kust" || true; } | wc -l)"
  assert_eq "deploy/overlays/kind/nfs/kustomization.yaml has no parent-directory raw-file imports" \
    "0" "${parent_refs// /}"
}

# ---------------------------------------------------------------------------
# Test 15: the composite action threads the flag
# Without the passthrough a CI job could set WITH_NFS on the job and still get
# the false default inside the deploy step.
# ---------------------------------------------------------------------------
@test "setup-e2e-infra threads WITH_NFS into deploy-infra.sh" {
  assert_file_contains_fixed "WITH_NFS reaches deploy-infra.sh" \
    "$SETUP_ACTION" \
    'WITH_NFS: ${{ env.WITH_NFS }}'
}
