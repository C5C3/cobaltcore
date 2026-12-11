#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-create-kind-cluster.sh creates the e2e cluster the way the CI
# jobs depend on: reset the runner, create, and on a failed creation reset again
# before retrying — the order that turns the failure mode of run 34707123151
# (`node(s) already exist for a cluster with the name "cobaltcore"`, a cluster a
# cancelled job left on a self-hosted runner) into a recovered job.
#
# The kind stub models the two behaviours that make the order matter: a creation
# refuses to run while node containers of that name exist, exactly as kind does,
# and a creation that fails leaves its partial cluster behind. A retry therefore
# only succeeds here if the script really reset the runner in front of it, so
# dropping that reset fails this test rather than surfacing a month later as a
# job that retries twice and fails twice.
#
# Under WITH_REGISTRY_CACHE=true the script renders the kind config with the
# containerd registry-mirror patch of hack/deploy-infra.sh into a temporary
# file. The kind stub keeps a copy of every config it is handed, so the tests
# read what kind received after the script removed its file. The cases that
# render for real skip without mikefarah yq.
#
# Before the first reset the script sweeps the brownfield Kolla test bed off
# the runner with hack/ci-kolla-sweep.sh, once, with KOLLA_OUT and
# KOLLA_AUDIT_FILE unset. A sweep stub logs the two variables it sees; a sweep
# that fails warns and the cluster is still created, a missing sweep script is
# a usage error before anything is reset, and no usage error runs the sweep.
#
# Usage: bin/bats tests/unit/hack/ci_create_kind_cluster.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

CREATE_SH="$PROJECT_ROOT/hack/ci-create-kind-cluster.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# tool_cache_arch — The architecture segment helm/kind-action's tool cache path
# carries, mirroring the case statement in the script under test.
tool_cache_arch() {
  case "$(uname -m)" in
    x86_64) echo "amd64" ;;
    aarch64 | arm64) echo "arm64" ;;
    *) echo "" ;;
  esac
}

# write_stubs <dir> <state>
# Declares kind and docker stubs and writes the reset-script stub into <dir>; the
# script under test calls it by its path. <state> is the host's kind node
# inventory, one `<id> <cluster>` line per node container; every stub appends its
# invocation to calls.log.
#
#   STUB_KIND_CREATE_FAILS  — how many leading create attempts fail (default 0)
#   STUB_KIND_CREATE_SILENT — `true` exits 0 without registering the cluster
#   STUB_RESET_EXIT         — exit code of the reset stub (default 0)
#   STUB_SWEEP_EXIT         — exit code of the Kolla sweep stub (default 0)
write_stubs() {
  local dir="$1" state="$2"
  mkdir -p "$dir"

  stub_script kind <<STUB
# Test stub kind — \`create cluster\`, \`get clusters\`. Creation behaves like the
# real thing: it refuses while node containers of that name exist, and a failed
# attempt leaves a partial cluster behind. See write_stubs() in
# tests/unit/hack/ci_create_kind_cluster.bats.
STATE="$state"
ATTEMPTS="\$STUB_DIR/state/create-attempts"

if [ "\$1" = get ] && [ "\$2" = clusters ]; then
  awk '{ print \$2 }' "\$STATE" | sort -u
  exit 0
fi

if [ "\$1" = create ] && [ "\$2" = cluster ]; then
  name=""
  for arg in "\$@"; do
    case "\$arg" in --name=*) name="\${arg#--name=}" ;; esac
  done

  if awk -v c="\$name" '\$2 == c { found = 1 } END { exit !found }' "\$STATE"; then
    echo "ERROR: failed to create cluster: node(s) already exist for a cluster with the name \"\$name\"" >&2
    exit 1
  fi

  attempt=\$((\$(cat "\$ATTEMPTS" 2>/dev/null || echo 0) + 1))
  echo "\$attempt" >"\$ATTEMPTS"

  # Keep what kind was handed: the script removes a rendered config on exit.
  for arg in "\$@"; do
    case "\$arg" in --config=*) cp "\${arg#--config=}" "\$STUB_DIR/state/config-\$attempt.yaml" ;; esac
  done

  if [ "\$attempt" -le "\${STUB_KIND_CREATE_FAILS:-0}" ]; then
    # A failed creation leaves its partial cluster on the host.
    echo "partial-\$attempt \$name" >>"\$STATE"
    echo "ERROR: failed to create cluster: could not start control-plane" >&2
    exit 1
  fi

  if [ "\${STUB_KIND_CREATE_SILENT:-false}" != true ]; then
    echo "node-\$attempt \$name" >>"\$STATE"
  fi
  exit 0
fi

echo "[kind-stub] unexpected invocation: \$*" >&2
exit 64
STUB

  stub_script docker <<STUB
# Test stub docker — the diagnostic reads of the script under test.
STATE="$state"
case "\$1" in
  ps)
    for arg in "\$@"; do
      case "\$arg" in
        label=io.x-k8s.kind.cluster=*)
          awk -v c="\${arg#label=io.x-k8s.kind.cluster=}" '\$2 == c { print \$1 }' "\$STATE"
          exit 0
          ;;
      esac
    done
    awk '{ print \$1 "\t" \$2 }' "\$STATE"
    ;;
  logs) echo "[stub node log]" ;;
  *)
    echo "[docker-stub] unexpected invocation: \$*" >&2
    exit 64
    ;;
esac
exit 0
STUB

  cat >"$dir/reset.sh" <<STUB
#!/bin/bash
# Test stub reset — drops the named cluster's node containers, the part the
# create script depends on. The real script's own behaviour is pinned in
# tests/unit/hack/ci_reset_kind_cluster.bats.
STATE="$state"
echo "reset \$*" >>"$STUB_DIR/calls.log"
if [ "\${STUB_RESET_EXIT:-0}" != 0 ]; then
  echo "::error::stub reset failed" >&2
  exit "\${STUB_RESET_EXIT}"
fi
awk -v c="\$1" '\$2 != c' "\$STATE" >"\$STATE.next"
mv "\$STATE.next" "\$STATE"
exit 0
STUB
  chmod +x "$dir/reset.sh"

  cat >"$dir/sweep.sh" <<STUB
#!/bin/bash
# Test stub Kolla sweep — logs the two variables the create script must unset
# for it. The real script's own behaviour is pinned in
# tests/unit/hack/ci_kolla_sweep.bats.
echo "sweep \$* KOLLA_OUT=\${KOLLA_OUT-<unset>} KOLLA_AUDIT_FILE=\${KOLLA_AUDIT_FILE-<unset>}" >>"$STUB_DIR/calls.log"
exit "\${STUB_SWEEP_EXIT:-0}"
STUB
  chmod +x "$dir/sweep.sh"
}

# new_case <state lines…> — Fresh temp dir with the given node inventory. Sets
# tmp of the caller to it. Called directly, not in $( ), because the stubs set
# STUB_DIR.
new_case() {
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  if [ "$#" -gt 0 ]; then
    printf '%s\n' "$@" >"$tmp/state"
  else
    : >"$tmp/state"
  fi
  write_stubs "$tmp/bin" "$tmp/state"
  mkdir -p "$tmp/tmpdir"
}

# run_create <tmp> [env assignments…] — Run the script under test from the
# repository root with PATH limited to the stubs and TMPDIR in the case
# directory, so a rendered config can be looked for after the run. Echoes
# combined stdout/stderr; returns its exit code.
run_create() {
  local tmp="$1"
  shift
  (
    cd "$PROJECT_ROOT"
    export PATH="$STUB_DIR/bin:/usr/bin:/bin"
    env -u CLUSTER_NAME -u KIND_CLUSTER -u KIND_CONFIG -u WITH_REGISTRY_CACHE \
      KIND_RESET_SCRIPT="$tmp/bin/reset.sh" \
      KOLLA_SWEEP_SCRIPT="$tmp/bin/sweep.sh" \
      KIND_CREATE_RETRY_DELAY=0 \
      TMPDIR="$tmp/tmpdir" \
      "$@" bash "$CREATE_SH"
  ) 2>&1
}

# count_in_log <pattern> — How many log lines match.
count_in_log() {
  stub_calls | grep -c -- "$1" | tr -d ' '
}

# config_args — The value of every --config= that kind was handed, one per
# attempt, in call order.
config_args() {
  sed -n 's/^kind create cluster .*--config=\([^ ]*\).*$/\1/p' "$STUB_DIR/calls.log"
}

# link_yq — Put the yq of the test's PATH beside the stubs: run_create limits
# PATH to them and /usr/bin:/bin, and yq may live elsewhere.
link_yq() {
  ln -sf "$(command -v yq)" "$STUB_DIR/bin/yq"
}

# assert_tmpdir_empty <tmp> — The script left no rendered config behind.
assert_tmpdir_empty() {
  assert_eq "the rendered config is gone after the run" "" "$(ls -A "$1/tmpdir")"
}

# assert_mirror_patch <description> <config> — The config's
# containerdConfigPatches points containerd's CRI registry at certs.d.
assert_mirror_patch() {
  assert_contains "$1" "$(yq '.containerdConfigPatches[]' "$2")" \
    'config_path = "/etc/containerd/certs.d"'
}

# ---------------------------------------------------------------------------
# Test A: the ordinary path
# ---------------------------------------------------------------------------
@test "resets the runner, then creates the cluster" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore

  assert_eq "exits 0" "0" "$status"
  assert_eq "resets the runner once" "1" "$(count_in_log "reset cobaltcore")"
  assert_eq "creates the cluster once" "1" "$(count_in_log "kind create cluster")"
  assert_contains "creates it with the name and the default wait" \
    "$(stub_calls)" "kind create cluster --name=cobaltcore --wait=60s"
  assert_not_contains "passes no kind config when none is given" \
    "$(stub_calls)" "--config"
  assert_file_matches "verifies kind knows the cluster" "$STUB_DIR/calls.log" "kind get clusters"
  assert_contains "reports the cluster as created" "$output" "Kind cluster 'cobaltcore' created."
}

# ---------------------------------------------------------------------------
# Test B: the kind config reaches kind
# ---------------------------------------------------------------------------
@test "passes the kind config through to the creation" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore \
    KIND_CONFIG="$PROJECT_ROOT/hack/kind-config.yaml"

  assert_eq "exits 0" "0" "$status"
  assert_contains "hands the config file to kind" \
    "$(stub_calls)" "--config=$PROJECT_ROOT/hack/kind-config.yaml"

  run run_create "$tmp" CLUSTER_NAME=cobaltcore KIND_CONFIG="$tmp/does-not-exist.yaml"

  assert_eq "a missing config is a usage error" "2" "$status"
  assert_contains "names the missing file" "$output" "::error::kind config '$tmp/does-not-exist.yaml' does not exist."
}

# ---------------------------------------------------------------------------
# Test C: the leftover that broke the CI job
# ---------------------------------------------------------------------------
@test "creates the cluster even when a cancelled job left one behind" {
  local tmp
  new_case "stale1 cobaltcore"

  run run_create "$tmp" CLUSTER_NAME=cobaltcore

  assert_eq "exits 0 instead of failing the job" "0" "$status"
  assert_eq "needs only one attempt" "1" "$(count_in_log "kind create cluster")"
  assert_not_contains "never hits the error that broke run 34707123151" \
    "$output" "node(s) already exist"
  assert_eq "the stale node is gone" "node-1 cobaltcore" "$(cat "$tmp/state")"
}

# ---------------------------------------------------------------------------
# Test D: a failed creation is retried on a reset runner
# ---------------------------------------------------------------------------
@test "retries a failed creation after resetting the partial cluster" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore STUB_KIND_CREATE_FAILS=1

  assert_eq "exits 0 on the second attempt" "0" "$status"
  assert_eq "attempts the creation twice" "2" "$(count_in_log "kind create cluster")"
  assert_eq "resets the runner before each attempt" "2" "$(count_in_log "reset cobaltcore")"
  assert_contains "says the first attempt failed" \
    "$output" "WARNING: creating 'cobaltcore' failed on attempt 1/2"
  assert_contains "dumps what the host looked like" \
    "$output" "kind node containers on this host"
  assert_eq "only the cluster of the successful attempt remains" \
    "node-2 cobaltcore" "$(cat "$tmp/state")"
}

# ---------------------------------------------------------------------------
# Test E: a creation that keeps failing fails the step
# ---------------------------------------------------------------------------
@test "fails the step when every attempt fails" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore \
    STUB_KIND_CREATE_FAILS=9 KIND_CREATE_ATTEMPTS=3

  assert_nonzero_exit "exits non-zero" "$status"
  assert_eq "honours KIND_CREATE_ATTEMPTS" "3" "$(count_in_log "kind create cluster")"
  assert_contains "annotates the failure for the job log" \
    "$output" "::error::kind cluster 'cobaltcore' could not be created in 3 attempt(s)."
  assert_file_matches "dumps the node logs for the failed attempts" "$STUB_DIR/calls.log" "docker logs --tail 30"
}

# ---------------------------------------------------------------------------
# Test F: a runner that cannot be cleared is not built on
# ---------------------------------------------------------------------------
@test "does not attempt a creation the leftover would break" {
  local tmp
  new_case "stale1 cobaltcore"

  run run_create "$tmp" CLUSTER_NAME=cobaltcore STUB_RESET_EXIT=1

  assert_nonzero_exit "exits non-zero" "$status"
  assert_eq "never calls kind create" "0" "$(count_in_log "kind create cluster")"
  assert_contains "says why it stopped" \
    "$output" "::error::the runner still carries a kind cluster that could not be removed"
}

# ---------------------------------------------------------------------------
# Test G: a creation that reports success without a cluster
# ---------------------------------------------------------------------------
@test "fails when kind reports success but lists no cluster" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore STUB_KIND_CREATE_SILENT=true

  assert_nonzero_exit "exits non-zero" "$status"
  assert_contains "annotates the mismatch" \
    "$output" "::error::'kind create cluster' reported success but kind does not list a cluster named 'cobaltcore'."
}

# ---------------------------------------------------------------------------
# The brownfield Kolla sweep in front of the creation
# ---------------------------------------------------------------------------
@test "sweeps the Kolla test bed once, before the first reset, without KOLLA_OUT and KOLLA_AUDIT_FILE" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore STUB_KIND_CREATE_FAILS=1 \
    KOLLA_OUT="$tmp/out" KOLLA_AUDIT_FILE="$tmp/out/audit-final.txt"

  assert_eq "exits 0" "0" "$status"
  assert_eq "sweeps once for two attempts" "1" "$(count_in_log "^sweep ")"
  assert_eq "resets in front of each attempt" "2" "$(count_in_log "reset cobaltcore")"
  assert_eq "the sweep comes first, without arguments and both variables" \
    "sweep  KOLLA_OUT=<unset> KOLLA_AUDIT_FILE=<unset>" "$(head -n 1 "$STUB_DIR/calls.log")"
  assert_file_not_exists "$tmp/out"
}

@test "a sweep that fails warns and the cluster is still created" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore STUB_SWEEP_EXIT=1

  assert_eq "exits 0" "0" "$status"
  assert_contains "warns about the residue" "$output" \
    "::warning::hack/ci-create-kind-cluster.sh: the Kolla-Ansible sweep exited 1; residue may be left on this runner"
  assert_eq "creates the cluster once" "1" "$(count_in_log "kind create cluster")"
  assert_eq "the cluster is there" "node-1 cobaltcore" "$(cat "$tmp/state")"
}

@test "a missing sweep script is a usage error before any reset" {
  local tmp
  new_case "stale1 cobaltcore"

  run run_create "$tmp" CLUSTER_NAME=cobaltcore KOLLA_SWEEP_SCRIPT="$tmp/does-not-exist.sh"

  assert_eq "exits 2" "2" "$status"
  assert_contains "names the missing file" "$output" \
    "::error::sweep script '$tmp/does-not-exist.sh' does not exist."
  assert_eq "resets nothing" "0" "$(count_in_log "reset ")"
  assert_eq "creates nothing" "0" "$(count_in_log "kind create cluster")"
  assert_eq "the leftover is untouched" "stale1 cobaltcore" "$(cat "$tmp/state")"
}

@test "a usage error exits 2 without running the sweep" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore KIND_CONFIG="$tmp/does-not-exist.yaml"

  assert_eq "exits 2" "2" "$status"
  assert_contains "names the missing config" "$output" \
    "::error::kind config '$tmp/does-not-exist.yaml' does not exist."
  assert_eq "never sweeps" "0" "$(count_in_log "^sweep ")"
}

# ---------------------------------------------------------------------------
# Test H: where the cluster name and the kind binary come from
# ---------------------------------------------------------------------------
@test "resolves the cluster name and the kind binary" {
  local tmp
  new_case

  # KIND_CLUSTER is what the workflow sets; CLUSTER_NAME is the explicit form.
  run run_create "$tmp" KIND_CLUSTER=cobaltcore
  assert_eq "falls back to KIND_CLUSTER" "0" "$status"
  assert_file_matches "creates the cluster KIND_CLUSTER names" \
    "$STUB_DIR/calls.log" "kind create cluster --name=cobaltcore"

  run run_create "$tmp"
  assert_eq "no cluster name is a usage error" "2" "$status"
  assert_contains "says what it needs" \
    "$output" "::error::hack/ci-create-kind-cluster.sh needs CLUSTER_NAME"

  run run_create "$tmp" CLUSTER_NAME=cobaltcore KIND_CREATE_ATTEMPTS=none
  assert_eq "a non-numeric attempt count is a usage error" "2" "$status"
  assert_contains "says what a valid value looks like" \
    "$output" "::error::KIND_CREATE_ATTEMPTS must be a positive integer"

  # helm/kind-action puts kind in the runner tool cache and appends the directory
  # to GITHUB_PATH. A PATH that did not carry over must not take the job down:
  # the cache layout is the fallback.
  local arch
  arch="$(tool_cache_arch)"
  if [ -z "$arch" ]; then
    skip "unknown architecture $(uname -m) has no tool-cache mapping"
  fi

  local cache="$tmp/tool-cache/kind/v0.32.0/$arch/kind/bin"
  mkdir -p "$cache"
  mv "$STUB_DIR/bin/kind" "$cache/kind"
  : >"$tmp/state"
  stub_calls_clear

  run run_create "$tmp" CLUSTER_NAME=cobaltcore \
    RUNNER_TOOL_CACHE="$tmp/tool-cache" KIND_VERSION=v0.32.0

  assert_eq "finds kind in the runner tool cache" "0" "$status"
  assert_contains "says which binary it used" "$output" "Kind binary  : $cache/kind"

  rm -rf "$tmp/tool-cache"
  : >"$tmp/state"
  stub_calls_clear

  run run_create "$tmp" CLUSTER_NAME=cobaltcore

  assert_eq "no kind anywhere is a usage error" "2" "$status"
  assert_contains "says kind is missing" "$output" "::error::kind is not on PATH"
}

# ---------------------------------------------------------------------------
# Test I: the registry cache renders the mirror patch into a temporary config
# ---------------------------------------------------------------------------
@test "WITH_REGISTRY_CACHE=true creates the cluster from a rendered config with the mirror patch" {
  require_mikefarah_yq
  local tmp
  new_case
  link_yq

  # KIND_HOST_PORT moves the host port of a cluster deploy-infra.sh creates.
  # Here it must not: without the flag kind gets the ports of KIND_CONFIG, so
  # with it the copy adds the patch and nothing else.
  run run_create "$tmp" CLUSTER_NAME=cobaltcore KIND_HOST_PORT=8443 \
    KIND_CONFIG=hack/kind-config.yaml WITH_REGISTRY_CACHE=true

  assert_eq "exits 0" "0" "$status"
  local config
  config="$(config_args)"
  assert_starts_with "kind gets a temporary config" "$config" "$tmp/tmpdir/cobaltcore-kind-config."
  assert_not_contains "not the checked-in one" "$(stub_calls)" "--config=hack/kind-config.yaml"
  assert_mirror_patch "the config kind got sets config_path to certs.d" "$STUB_DIR/state/config-1.yaml"
  assert_eq "the rest of the config is hack/kind-config.yaml" \
    "$(yq '.' "$PROJECT_ROOT/hack/kind-config.yaml")" \
    "$(yq 'del(.containerdConfigPatches)' "$STUB_DIR/state/config-1.yaml")"
  assert_tmpdir_empty "$tmp"
}

# ---------------------------------------------------------------------------
# Test J: every attempt uses the one rendered file
# ---------------------------------------------------------------------------
@test "a retried creation reuses the rendered config, which is gone after the run" {
  require_mikefarah_yq
  local tmp
  new_case
  link_yq

  run run_create "$tmp" CLUSTER_NAME=cobaltcore \
    KIND_CONFIG=hack/kind-config.yaml WITH_REGISTRY_CACHE=true STUB_KIND_CREATE_FAILS=1

  assert_eq "exits 0 on the second attempt" "0" "$status"
  local first second
  first="$(config_args | sed -n 1p)"
  second="$(config_args | sed -n 2p)"
  assert_starts_with "the first attempt gets the rendered config" "$first" "$tmp/tmpdir/"
  assert_eq "the second attempt gets the same file" "$first" "$second"
  assert_mirror_patch "the first attempt's config carries the patch" "$STUB_DIR/state/config-1.yaml"
  assert_mirror_patch "the second attempt's config carries the patch" "$STUB_DIR/state/config-2.yaml"
  if [ -e "$first" ]; then
    assert_eq "the rendered config is removed on exit" "gone" "still there: $first"
  fi
  assert_tmpdir_empty "$tmp"
}

# ---------------------------------------------------------------------------
# Test K: without the flag nothing changes and yq is never called
# ---------------------------------------------------------------------------
@test "unset, empty or false WITH_REGISTRY_CACHE hands kind the checked-in config" {
  local tmp setting
  new_case
  stub_script yq <<'STUB'
exit 0
STUB

  for setting in unset empty false; do
    stub_calls_clear
    case "$setting" in
      unset) run run_create "$tmp" CLUSTER_NAME=cobaltcore KIND_CONFIG=hack/kind-config.yaml ;;
      empty) run run_create "$tmp" CLUSTER_NAME=cobaltcore KIND_CONFIG=hack/kind-config.yaml WITH_REGISTRY_CACHE= ;;
      false) run run_create "$tmp" CLUSTER_NAME=cobaltcore KIND_CONFIG=hack/kind-config.yaml WITH_REGISTRY_CACHE=false ;;
    esac
    assert_eq "$setting: exits 0" "0" "$status"
    assert_eq "$setting: kind gets --config=hack/kind-config.yaml" \
      "hack/kind-config.yaml" "$(config_args)"
    assert_eq "$setting: yq is never called" "0" "$(count_in_log "^yq ")"
  done
}

# ---------------------------------------------------------------------------
# Test L: the cache needs a config to patch
# ---------------------------------------------------------------------------
@test "WITH_REGISTRY_CACHE=true without KIND_CONFIG is a usage error" {
  local tmp
  new_case

  run run_create "$tmp" CLUSTER_NAME=cobaltcore KIND_CONFIG= WITH_REGISTRY_CACHE=true

  assert_eq "exits 2" "2" "$status"
  assert_contains "says why" "$output" \
    "::error::WITH_REGISTRY_CACHE=true needs KIND_CONFIG: the mirror patch goes into that file."
  assert_eq "never calls kind" "0" "$(count_in_log "^kind ")"
}

# ---------------------------------------------------------------------------
# Test M: a render that fails, or that writes no patch, creates no cluster
# ---------------------------------------------------------------------------
@test "a failed render or a render without the patch creates no cluster" {
  local tmp
  new_case

  # A PATH of the stubs and the few tools the path to the render needs:
  # /usr/bin may hold yq.
  local bin="$tmp/bin-noyq" tool
  mkdir -p "$bin"
  cp "$STUB_DIR/bin/kind" "$STUB_DIR/bin/docker" "$bin/"
  for tool in cp date dirname grep mktemp rm; do
    ln -sf "$(command -v "$tool")" "$bin/$tool"
  done

  run env -u CLUSTER_NAME -u KIND_CLUSTER -u KIND_CONFIG -u WITH_REGISTRY_CACHE \
    PATH="$bin" TMPDIR="$tmp/tmpdir" KIND_RESET_SCRIPT="$tmp/bin/reset.sh" \
    CLUSTER_NAME=cobaltcore KIND_CONFIG="$PROJECT_ROOT/hack/kind-config.yaml" \
    WITH_REGISTRY_CACHE=true "$BASH" "$CREATE_SH"

  assert_eq "no yq on PATH exits 1" "1" "$status"
  assert_contains "the render names the missing yq" "$output" \
    "rendering the kind config requires 'yq' on PATH"
  assert_contains "says the render failed" "$output" \
    "::error::rendering the kind config for the registry cache failed."
  assert_eq "never calls kind" "0" "$(count_in_log "^kind ")"
  assert_tmpdir_empty "$tmp"

  # A yq that passes deploy-infra.sh's mikefarah probe and then writes
  # nothing: the render returns 0, and only the check of the file stops it.
  stub_script yq <<'STUB'
if [ -n "${YQ_PROBE:-}" ]; then echo 1; fi
exit 0
STUB
  stub_calls_clear

  run run_create "$tmp" CLUSTER_NAME=cobaltcore \
    KIND_CONFIG=hack/kind-config.yaml WITH_REGISTRY_CACHE=true

  assert_eq "a yq that writes no patch exits 1" "1" "$status"
  assert_contains "says the render failed" "$output" \
    "::error::rendering the kind config for the registry cache failed."
  assert_not_contains "the render itself reported nothing wrong" "$output" "ERROR:"
  assert_eq "the yq stub ran" "1" "$(count_in_log "^yq -i ")"
  assert_eq "never calls kind" "0" "$(count_in_log "^kind ")"
  assert_tmpdir_empty "$tmp"
}
