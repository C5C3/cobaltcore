#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh `cap_node_nofile`: it lowers containerd's
# RLIMIT_NOFILE on every kind node so uWSGI workloads (Keystone) do not
# OOM-crashloop under Docker Desktop's LimitNOFILE=infinity default (#546).
#
# The function is exercised in a subshell with recording stubs for kind/docker/
# kubectl prepended to PATH, so no real cluster is touched. The call log holds
# the argv of docker, letting us assert the drop-in content and the
# containerd restart without a running node.
#
# Usage: bin/bats tests/unit/hack/deploy_infra_nofile.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_recording_stubs
# Declares kind/docker/kubectl shims:
#   kind    — `kind get nodes --name X` echoes $KIND_NODES (space/newline sep).
#   docker  — answers the convergence probe, else exits $DOCKER_EXIT.
#   kubectl — `kubectl get nodes -o json` returns one Ready node so
#             wait_for_node_ready returns on the first poll (no sleep).
make_recording_stubs() {
  stub_script kind <<'STUB'
if [ "${1:-}" = "get" ] && [ "${2:-}" = "nodes" ]; then
  printf '%s\n' ${KIND_NODES:-}
fi
STUB

  stub_script docker <<'STUB'
# Convergence probe of the containerd nofile cap — the read-only `docker exec`
# that inspects the node (the write path is told apart by its `printf`). This
# models node state, so each leg is answered only if the probe actually asks
# for it; a probe that drops a leg gets the weaker answer a real node gives:
#   grep "LimitNOFILE=<n>" ... nofile.conf   → matched against $NOFILE_CURRENT
#   systemctl show containerd -p LimitNOFILE → matched against $NOFILE_EFFECTIVE
# Unset ⇒ absent/uncapped ⇒ that leg misses ⇒ the write path runs.
argv="$*"
if [ "${1:-}" = "exec" ] && [[ "$argv" == *nofile.conf* && "$argv" != *printf* ]]; then
  # Read the requested value back out of the probe rather than duplicating the
  # script's NODE_NOFILE_LIMIT default here.
  limit="${argv#*LimitNOFILE=}"
  limit="${limit%%[\" ]*}"
  case "${NOFILE_CURRENT:-}" in
    *"LimitNOFILE=${limit}"*) ;;
    *) exit 1 ;;
  esac
  if [[ "$argv" == *"systemctl show containerd"* && "${NOFILE_EFFECTIVE:-}" != "${limit}" ]]; then
    exit 1
  fi
  exit 0
fi
exit "${DOCKER_EXIT:-0}"
STUB

  stub_on kubectl '*'
  stub_on kubectl 'get nodes' \
    --out '{"items":[{"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}'
  stub_on kubectl 'get nodes *' \
    --out '{"items":[{"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}'
}

# docker_calls
# Prints the docker calls, each with its name. Their scripts span lines, so it
# drops the one-line calls to kind and kubectl from the log instead of
# selecting the lines that start with docker.
docker_calls() {
  stub_calls | sed -e '/^kind /d' -e '/^kubectl /d'
}

# run_cap
# Sources deploy-infra.sh in a subshell with the stubs prepended to PATH and
# invokes cap_node_nofile. The caller controls behaviour via the exported env:
# KIND_NODES, DOCKER_EXIT, NODE_NOFILE_LIMIT (set/unset),
# NOFILE_CURRENT (the drop-in the probe's `grep` leg matches against; unset ⇒
# the file is absent) and NOFILE_EFFECTIVE (what the probe's `systemctl show`
# leg reports for the running containerd; unset ⇒ uncapped).
# Echoes combined stdout/stderr.
run_cap() {
  (
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    cap_node_nofile
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: default limit is written and containerd restarted on the one node
# ---------------------------------------------------------------------------
@test "cap_node_nofile writes the default 1048576 drop-in and restarts containerd" {
  make_recording_stubs

  export KIND_NODES="cobaltcore-control-plane"
  export DOCKER_EXIT=0
  unset NODE_NOFILE_LIMIT   # exercise the built-in 1048576 default
  unset NOFILE_CURRENT      # no existing drop-in  → probe misses → write path
  unset NOFILE_EFFECTIVE    # containerd still uncapped

  run run_cap

  local docker_log
  docker_log="$(docker_calls)"

  assert_contains "docker exec targets the node" "$docker_log" "docker exec cobaltcore-control-plane"
  assert_contains "drop-in sets the default LimitNOFILE" "$docker_log" "LimitNOFILE=1048576"
  assert_contains "drop-in path is the containerd service dir" "$docker_log" "/etc/systemd/system/containerd.service.d/nofile.conf"
  assert_contains "containerd is restarted" "$docker_log" "systemctl restart containerd"
  assert_contains "log confirms the applied limit" "$output" "containerd RLIMIT_NOFILE set to 1048576"
}

# ---------------------------------------------------------------------------
# Test 2: NODE_NOFILE_LIMIT override flows into the drop-in
# ---------------------------------------------------------------------------
@test "cap_node_nofile honours a NODE_NOFILE_LIMIT override" {
  make_recording_stubs

  export KIND_NODES="cobaltcore-control-plane"
  export DOCKER_EXIT=0
  export NODE_NOFILE_LIMIT=524288
  unset NOFILE_CURRENT      # no existing drop-in  → probe misses → write path
  unset NOFILE_EFFECTIVE    # containerd still uncapped

  run run_cap

  local docker_log
  docker_log="$(docker_calls)"
  assert_contains "override value lands in the drop-in" "$docker_log" "LimitNOFILE=524288"
  assert_not_contains "default value is not used" "$docker_log" "LimitNOFILE=1048576"
}

# ---------------------------------------------------------------------------
# Test 3: empty NODE_NOFILE_LIMIT opts out entirely
# ---------------------------------------------------------------------------
@test "an explicitly-empty NODE_NOFILE_LIMIT skips the cap" {
  make_recording_stubs

  export KIND_NODES="cobaltcore-control-plane"
  export DOCKER_EXIT=0
  export NODE_NOFILE_LIMIT=""   # explicit opt-out (preserved by `-`, not `:-`)

  run run_cap

  assert_contains "log reports the skip" "$output" "skipping containerd RLIMIT_NOFILE cap"
  assert_eq "docker is never invoked when opted out" "" "$(docker_calls)"
}

# ---------------------------------------------------------------------------
# Test 4: no kind nodes → warn and return without touching docker
# ---------------------------------------------------------------------------
@test "cap_node_nofile warns and no-ops when the cluster has no nodes" {
  make_recording_stubs

  export KIND_NODES=""          # kind returns no node names
  export DOCKER_EXIT=0
  unset NODE_NOFILE_LIMIT

  run run_cap

  assert_contains "log warns about the missing nodes" "$output" "no kind nodes found"
  assert_eq "docker is never invoked without nodes" "" "$(docker_calls)"
}

# ---------------------------------------------------------------------------
# Test 5: every node in a multi-node cluster is patched
# ---------------------------------------------------------------------------
@test "cap_node_nofile patches every node in a multi-node cluster" {
  make_recording_stubs

  export KIND_NODES=$'cobaltcore-control-plane\ncobaltcore-worker'
  export DOCKER_EXIT=0
  unset NODE_NOFILE_LIMIT
  unset NOFILE_CURRENT      # no existing drop-in  → probe misses → write path
  unset NOFILE_EFFECTIVE    # containerd still uncapped

  run run_cap

  local docker_log
  docker_log="$(docker_calls)"
  assert_contains "control-plane node is patched" "$docker_log" "docker exec cobaltcore-control-plane"
  assert_contains "worker node is patched" "$docker_log" "docker exec cobaltcore-worker"
}

# ---------------------------------------------------------------------------
# Test 6: a docker failure warns but does not abort the deploy
# ---------------------------------------------------------------------------
@test "a failing docker exec warns but cap_node_nofile still returns 0" {
  make_recording_stubs

  export KIND_NODES="cobaltcore-control-plane"
  export DOCKER_EXIT=1          # docker exec fails
  unset NODE_NOFILE_LIMIT
  unset NOFILE_CURRENT      # probe misses → write path (which then fails)
  unset NOFILE_EFFECTIVE

  run run_cap

  assert_eq "cap_node_nofile returns 0 despite the failure" "0" "$status"
  assert_contains "log warns about the failed node" "$output" "failed to cap RLIMIT_NOFILE on cobaltcore-control-plane"
}

# ---------------------------------------------------------------------------
# Test 7: a node already capped in BOTH legs is skipped — no restart, no wait
# ---------------------------------------------------------------------------
@test "cap_node_nofile skips the restart when drop-in and containerd both match" {
  make_recording_stubs

  export KIND_NODES="cobaltcore-control-plane"
  export DOCKER_EXIT=0
  unset NODE_NOFILE_LIMIT   # exercise the built-in 1048576 default
  # The node reports the exact drop-in the function would write AND a running
  # containerd already at that limit, so both the restart and the node-Ready
  # wait are skipped.
  export NOFILE_CURRENT=$'[Service]\nLimitNOFILE=1048576'
  export NOFILE_EFFECTIVE=1048576

  run run_cap

  local docker_log
  docker_log="$(docker_calls)"

  assert_contains "the drop-in leg of the probe is issued" "$docker_log" \
    'grep -qx "LimitNOFILE=1048576" '
  assert_contains "the effective-limit leg of the probe is issued" "$docker_log" \
    "systemctl show containerd -p LimitNOFILE --value"
  assert_not_contains "containerd is NOT restarted on a match" "$docker_log" "systemctl restart containerd"
  assert_contains "log reports the skip" "$output" "already capped"
  assert_not_contains "the node-Ready wait is skipped too" "$output" "for all nodes to be Ready"

  unset NOFILE_CURRENT
  unset NOFILE_EFFECTIVE
}

# ---------------------------------------------------------------------------
# Test 8: drop-in present but containerd NOT capped → the node is still patched
#
# Regression guard for the write-succeeded/restart-failed state: a prior run
# wrote the drop-in and then failed `systemctl restart containerd`, so the file
# is on disk while containerd keeps the inherited ~1e9 limit. A file-only
# convergence check would skip the node forever and report a clean deploy while
# Keystone OOM-crashloops (#546); the effective-limit leg must force the retry.
# ---------------------------------------------------------------------------
@test "cap_node_nofile re-patches a node whose drop-in exists but containerd is uncapped" {
  make_recording_stubs

  export KIND_NODES="cobaltcore-control-plane"
  export DOCKER_EXIT=0
  unset NODE_NOFILE_LIMIT   # exercise the built-in 1048576 default
  export NOFILE_CURRENT=$'[Service]\nLimitNOFILE=1048576'   # file written...
  export NOFILE_EFFECTIVE=1073741816                        # ...restart never took

  run run_cap

  local docker_log
  docker_log="$(docker_calls)"

  assert_not_contains "the node is NOT reported as already capped" "$output" "already capped"
  assert_contains "the drop-in is rewritten" "$docker_log" "LimitNOFILE=1048576"
  assert_contains "containerd IS restarted" "$docker_log" "systemctl restart containerd"
  assert_contains "log confirms the applied limit" "$output" "containerd RLIMIT_NOFILE set to 1048576"

  unset NOFILE_CURRENT
  unset NOFILE_EFFECTIVE
}
