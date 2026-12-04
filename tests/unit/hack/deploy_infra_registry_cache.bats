#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh gates the transparent registry pull-through cache
# (#564) behind WITH_REGISTRY_CACHE so the default Quick Start and every job
# that leaves it unset stay byte-for-byte unchanged, and that the three moving
# parts are correct:
#
#   - render_kind_config injects the containerd `config_path` registry-mirror
#     patch ONLY when WITH_REGISTRY_CACHE=true (and never touches the checked-in
#     hack/kind-config.yaml when the flag is off: hack/ci-create-kind-cluster.sh
#     hands that file to kind as it is for every job without the flag).
#   - start_registry_cache creates one labelled distribution-registry proxy per
#     upstream on the kind network, in proxy mode via REGISTRY_PROXY_REMOTEURL,
#     with storage deletion on so the 7-day expiry can remove a blob,
#     backed by a persistent volume, and is idempotent (a running proxy is left
#     alone). Each proxy's log line carries the size of its volume, or
#     `size unknown`, so a job log tells a warm runner from a cold one.
#   - wire_node_registry_mirror writes a certs.d/<host>/hosts.toml per node/host
#     naming the upstream `server` fallback and the mirror host.
#
# Same strategy as the sibling
# deploy_infra_nofile.bats / deploy_infra_chaos_flag.bats: source the
# script (its BASH_SOURCE guard keeps main() from auto-running) and exercise the
# functions against recording stubs for docker/kind on PATH — no real cluster or
# Docker daemon is touched.
#
# Usage: bin/bats tests/unit/hack/deploy_infra_registry_cache.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# resolve_flag [env_var=value...]
# Sources deploy-infra.sh in a subshell with the supplied env overrides and
# echoes the resolved WITH_REGISTRY_CACHE default.
resolve_flag() {
  (
    for assignment in "$@"; do
      export "${assignment?}"
    done
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    printf '%s' "${WITH_REGISTRY_CACHE}"
  )
}

# make_docker_stub
# A recording docker/kind stub. kind writes no line to calls.log, so that it
# holds the docker calls alone: some span lines, which no filter keeps. docker
# returns per-subcommand exit codes driven by the environment:
#   network inspect → $DOCKER_NETWORK_EXISTS (default 0 = exists)
#   volume inspect  → 1 (absent, so `volume create` runs)
#   inspect -f …    → prints $DOCKER_RUNNING (default false = recreate)
#   exec … grep … config.toml → $NODE_CONFIG_PATH_EXISTS (default 0 = present,
#     so the config_path probe stays quiet unless a test opts into the warning)
#   exec … du -sh /var/lib/registry → prints "$DOCKER_DU_SIZE<TAB>/var/lib/registry"
#     (default 3.1G); exits 1 under DOCKER_DU_FAILS=1, prints nothing under
#     DOCKER_DU_EMPTY=1
#   everything else → 0
# kind prints $KIND_NODES for `kind get nodes`.
make_docker_stub() {
  stub_script docker <<'STUB'
case "${1:-}" in
  network)
    if [ "${2:-}" = "inspect" ]; then exit "${DOCKER_NETWORK_EXISTS:-0}"; fi
    exit 0 ;;
  volume)
    if [ "${2:-}" = "inspect" ]; then exit 1; fi   # always "absent" → create
    exit 0 ;;
  inspect)
    printf '%s' "${DOCKER_RUNNING:-false}"; exit 0 ;;
  exec)
    # The config_path probe: `docker exec <node> grep -q … config.toml`.
    for arg in "$@"; do
      if [ "$arg" = "/etc/containerd/config.toml" ]; then
        exit "${NODE_CONFIG_PATH_EXISTS:-0}"
      fi
      if [ "$arg" = "du" ]; then
        [ "${DOCKER_DU_FAILS:-0}" = 0 ] || exit 1
        [ "${DOCKER_DU_EMPTY:-0}" = 0 ] || exit 0
        printf '%s\t/var/lib/registry\n' "${DOCKER_DU_SIZE:-3.1G}"
        exit 0
      fi
    done
    exit 0 ;;
  *)
    exit 0 ;;
esac
STUB

  stub_script --no-log kind <<'STUB'
if [ "${1:-}" = "get" ] && [ "${2:-}" = "nodes" ]; then
  printf '%s\n' ${KIND_NODES:-}
fi
STUB
}

# ---------------------------------------------------------------------------
# Test 1: WITH_REGISTRY_CACHE default + explicit values
# ---------------------------------------------------------------------------
@test "WITH_REGISTRY_CACHE defaults to false and is preserved" {
  local resolved
  resolved="$(unset WITH_REGISTRY_CACHE; resolve_flag)"
  assert_eq "WITH_REGISTRY_CACHE defaults to false" "false" "$resolved"

  resolved="$(resolve_flag WITH_REGISTRY_CACHE=true)"
  assert_eq "WITH_REGISTRY_CACHE=true is preserved" "true" "$resolved"

  resolved="$(resolve_flag WITH_REGISTRY_CACHE=false)"
  assert_eq "WITH_REGISTRY_CACHE=false is preserved" "false" "$resolved"
}

# ---------------------------------------------------------------------------
# Test 2: REGISTRY_CACHE_IMAGE is pinned by tag AND digest (reproducible +
# Renovate-able)
# ---------------------------------------------------------------------------
@test "REGISTRY_CACHE_IMAGE is pinned by tag and sha256 digest" {
  local img
  img="$(
    unset REGISTRY_CACHE_IMAGE
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    printf '%s' "${REGISTRY_CACHE_IMAGE}"
  )"
  assert_starts_with "REGISTRY_CACHE_IMAGE is the distribution-registry image" \
    "$img" "registry:"
  assert_contains "REGISTRY_CACHE_IMAGE carries a sha256 digest" "$img" "@sha256:"
}

# ---------------------------------------------------------------------------
# Test 3: render_kind_config injects the containerd patch only when enabled
# ---------------------------------------------------------------------------
@test "render_kind_config injects config_path only under WITH_REGISTRY_CACHE=true" {
  require_tool yq

  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  # Flag ON → containerdConfigPatches present with config_path.
  (
    WITH_REGISTRY_CACHE=true
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    render_kind_config "$tmp/on.yaml"
  )
  assert_file_matches "config_path is injected when enabled" \
    "$tmp/on.yaml" 'config_path = "/etc/containerd/certs.d"'
  assert_file_matches "the CRI registry table is injected when enabled" \
    "$tmp/on.yaml" 'io.containerd.grpc.v1.cri'

  # Flag OFF (default) → verbatim copy, no patch, so CI is unchanged.
  (
    unset WITH_REGISTRY_CACHE
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    WITH_REGISTRY_CACHE=false render_kind_config "$tmp/off.yaml"
  )
  if grep -q 'containerdConfigPatches' "$tmp/off.yaml"; then
    fail "render_kind_config injected a patch with the flag off"
  else
    check_passed "no containerdConfigPatches when the flag is off (CI unchanged)"
  fi
}

# ---------------------------------------------------------------------------
# Test 4: start_registry_cache brings up one labelled proxy per upstream
# ---------------------------------------------------------------------------
@test "start_registry_cache creates one registry proxy per upstream on the kind network" {
  make_docker_stub

  local output
  output="$(
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    export DOCKER_RUNNING="false"           # nothing running → create all
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    WITH_REGISTRY_CACHE=true start_registry_cache 2>&1
  )"

  local log
  log="$(stub_calls)"

  # One `docker run` per upstream, each with the pinned image + persistence + label.
  local runs
  runs="$(grep -c 'docker run -d' "$STUB_DIR/calls.log")"
  assert_eq "one docker run per upstream (5)" "5" "$runs"

  assert_contains "dockerio proxy is created" "$log" "--name registry-cache-dockerio"
  assert_contains "ghcr proxy is created" "$log" "--name registry-cache-ghcr"
  assert_contains "k8s proxy is created" "$log" "--name registry-cache-k8s"
  assert_contains "quay proxy is created" "$log" "--name registry-cache-quay"
  assert_contains "external-secrets vanity proxy is created" "$log" "--name registry-cache-eso"
  assert_not_contains "no proxy for the retired mariadb vanity host" "$log" "--name registry-cache-mariadb"

  assert_contains "containers join the kind network" "$log" "--network kind"
  assert_contains "containers carry the purge label" "$log" "--label cobaltcore.registry-cache=true"
  assert_contains "containers use the pinned registry image" "$log" "registry:"
  assert_contains "containers restart unless stopped" "$log" "--restart unless-stopped"
  assert_contains "storage volume is mounted at the registry data dir" "$log" "registry-cache-dockerio-data:/var/lib/registry"

  # Proxy mode is configured purely via REGISTRY_PROXY_REMOTEURL (no config file).
  assert_contains "docker.io proxy points at the Docker Hub v2 endpoint" \
    "$log" "REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io"
  assert_contains "quay proxy points at quay.io" \
    "$log" "REGISTRY_PROXY_REMOTEURL=https://quay.io"
  assert_contains "external-secrets proxy points at its vanity host" \
    "$log" "REGISTRY_PROXY_REMOTEURL=https://oci.external-secrets.io"
  assert_not_contains "no Zot config is mounted anymore" "$log" "/etc/zot/config.json"
  # Without storage deletion the 7-day expiry of registry 2.8.3 fails on every
  # blob and leaves it on the volume.
  assert_contains "the proxies may delete the blobs their TTL expires" \
    "$log" "REGISTRY_STORAGE_DELETE_ENABLED=true"

  # Persistent volumes are created with the same label so teardown can find them.
  assert_contains "a labelled volume is created" "$log" "docker volume create --label cobaltcore.registry-cache=true registry-cache-ghcr-data"

  # The log line of a started proxy says how much its volume holds.
  assert_contains "a started proxy logs the size du reads from its volume" \
    "$output" "  registry-cache-ghcr: started (ghcr.io → https://ghcr.io), 3.1G cached."
  assert_contains "du reads the registry storage of the proxy" \
    "$log" "docker exec registry-cache-ghcr du -sh /var/lib/registry"
}

# ---------------------------------------------------------------------------
# Test 5: start_registry_cache is idempotent — a running proxy is left alone
# ---------------------------------------------------------------------------
@test "start_registry_cache does not recreate an already-running proxy" {
  make_docker_stub

  local output
  output="$(
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    export DOCKER_RUNNING="true"            # all five already running
    export DOCKER_DU_SIZE="812M"
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    WITH_REGISTRY_CACHE=true start_registry_cache 2>&1
  )"

  local runs
  runs="$(grep -c 'docker run -d' "$STUB_DIR/calls.log" || true)"
  assert_eq "no docker run when every proxy is already running" "0" "$runs"
  # Idempotent path re-attaches to the network instead.
  assert_file_matches "running proxies are (re)connected to the kind network" \
    "$STUB_DIR/calls.log" "docker network connect kind registry-cache-dockerio"
  # A warm runner shows as `already running` with what the volume holds.
  assert_contains "a running proxy logs the size du reads from its volume" \
    "$output" "  registry-cache-ghcr: already running (ghcr.io → https://ghcr.io), 812M cached."
}

# ---------------------------------------------------------------------------
# Test 5b: a size that cannot be read never fails the deploy
# ---------------------------------------------------------------------------
@test "start_registry_cache logs size unknown and returns 0 when du cannot answer" {
  make_docker_stub

  local output rc=0 mode
  for mode in DOCKER_DU_FAILS DOCKER_DU_EMPTY; do
    stub_calls_clear
    rc=0
    output="$(
      PATH="$STUB_DIR/bin:$PATH"; export PATH
      export DOCKER_RUNNING="true" "$mode=1"
      # shellcheck source=/dev/null
      source "$DEPLOY_INFRA_SH"
      WITH_REGISTRY_CACHE=true start_registry_cache 2>&1
    )" || rc=$?

    assert_eq "$mode: start_registry_cache returns 0" "0" "$rc"
    assert_contains "$mode: the running proxy logs size unknown" \
      "$output" "  registry-cache-ghcr: already running (ghcr.io → https://ghcr.io), size unknown."
    assert_eq "$mode: every proxy logs size unknown" "5" \
      "$(grep -c ', size unknown\.$' <<<"$output" | tr -d ' ')"

    # The `|| rc=$?` above turns errexit off inside the substitution, so call
    # the helper in a shell of its own as well, under the `set -e` the sourced
    # script sets: a non-zero return would end it before the echo.
    rc=0
    output="$(
      PATH="$STUB_DIR/bin:$PATH"; export PATH
      export DOCKER_RUNNING="true" "$mode=1"
      bash -c 'source "$1"; registry_cache_size registry-cache-ghcr; echo returned' \
        _ "$DEPLOY_INFRA_SH" 2>&1
    )" || rc=$?
    assert_eq "$mode: registry_cache_size under set -e exits 0" "0" "$rc"
    assert_eq "$mode: registry_cache_size echoes size unknown and returns" \
      "size unknown
returned" "$output"
  done

  # A proxy started on this run takes the same path.
  stub_calls_clear
  rc=0
  output="$(
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    export DOCKER_RUNNING="false" DOCKER_DU_FAILS=1
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    WITH_REGISTRY_CACHE=true start_registry_cache 2>&1
  )" || rc=$?
  assert_eq "a started proxy without a size returns 0" "0" "$rc"
  assert_contains "a started proxy logs size unknown" \
    "$output" "  registry-cache-ghcr: started (ghcr.io → https://ghcr.io), size unknown."
}

# ---------------------------------------------------------------------------
# Test 6: start_registry_cache is a no-op when the flag is off
# ---------------------------------------------------------------------------
@test "start_registry_cache is a no-op with WITH_REGISTRY_CACHE=false" {
  make_docker_stub

  (
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    WITH_REGISTRY_CACHE=false start_registry_cache
  ) >/dev/null 2>&1

  assert_eq "docker is never invoked when the cache is off" "" "$(stub_calls)"
}

# ---------------------------------------------------------------------------
# Test 7: wire_node_registry_mirror writes a hosts.toml per node/host
# ---------------------------------------------------------------------------
@test "wire_node_registry_mirror wires every node's containerd at the caches" {
  make_docker_stub

  (
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    export KIND_NODES=$'cobaltcore-control-plane\ncobaltcore-worker'
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    WITH_REGISTRY_CACHE=true wire_node_registry_mirror
  ) >/dev/null 2>&1

  local log
  log="$(stub_calls)"

  # One config_path probe per node + one write exec per node per upstream:
  # 2 probes + 2 nodes × 5 upstreams = 12 docker exec calls.
  local execs
  execs="$(grep -c 'docker exec' "$STUB_DIR/calls.log" || true)"
  assert_eq "one probe per node + one exec per node per upstream (2+10=12)" "12" "$execs"

  # Each exec passes the host/server/mirror as env so the node shell writes the
  # right hosts.toml. Spot-check docker.io, quay, and a vanity front.
  assert_contains "docker.io server fallback is passed" \
    "$log" "HOSTS_SERVER=https://registry-1.docker.io"
  assert_contains "docker.io mirror host is passed" \
    "$log" "HOSTS_MIRROR=http://registry-cache-dockerio:5000"
  assert_contains "control-plane node is targeted" "$log" "docker exec -e HOSTS_HOST=docker.io"
  assert_contains "worker node is targeted for quay" "$log" "HOSTS_MIRROR=http://registry-cache-quay:5000"
  assert_contains "the external-secrets vanity host is wired" \
    "$log" "HOSTS_HOST=oci.external-secrets.io"

  # The inner node script (part of argv) writes the certs.d hosts.toml with the
  # pull/resolve fallback capabilities.
  assert_contains "hosts.toml goes under certs.d" "$log" "/etc/containerd/certs.d"
  assert_contains "mirror advertises pull+resolve (origin fallback)" \
    "$log" 'capabilities = ["pull", "resolve"]'
}

# ---------------------------------------------------------------------------
# Test 8: wire_node_registry_mirror warns when containerd lacks the config_path
# ---------------------------------------------------------------------------
@test "wire_node_registry_mirror warns (but still writes) when config_path is absent" {
  make_docker_stub

  local output
  output="$(
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    export KIND_NODES="cobaltcore-control-plane"
    export NODE_CONFIG_PATH_EXISTS=1        # cluster created WITHOUT the flag
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    WITH_REGISTRY_CACHE=true wire_node_registry_mirror 2>&1
  )"

  assert_contains "the warning names the missing config_path setting" "$output" "config_path"
  assert_contains "the warning names the recreate remedy" "$output" "recreate"

  # Warn-only: the hosts.toml mirror files are still written.
  local log
  log="$(stub_calls)"
  assert_contains "hosts.toml writes still run despite the warning" "$log" "HOSTS_HOST=docker.io"
}

# ---------------------------------------------------------------------------
# Test 9: no warning when containerd already carries the config_path setting
# ---------------------------------------------------------------------------
@test "wire_node_registry_mirror stays quiet when config_path is present" {
  make_docker_stub

  local output
  output="$(
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    export KIND_NODES="cobaltcore-control-plane"
    export NODE_CONFIG_PATH_EXISTS=0        # cluster created WITH the flag
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    WITH_REGISTRY_CACHE=true wire_node_registry_mirror 2>&1
  )"

  assert_not_contains "no config_path warning when the setting is present" "$output" "config_path"

  local log
  log="$(stub_calls)"
  assert_contains "hosts.toml writes still run" "$log" "HOSTS_HOST=docker.io"
}

# ---------------------------------------------------------------------------
# Test 10: main() gates both calls behind WITH_REGISTRY_CACHE
# ---------------------------------------------------------------------------
@test "main() gates start_registry_cache + wire_node_registry_mirror behind the flag" {
  # The call sites must be preceded by a WITH_REGISTRY_CACHE==true gate.
  local start_line wire_line gate_line
  start_line="$(grep -n '^[[:space:]]*start_registry_cache$' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  wire_line="$(grep -n '^[[:space:]]*wire_node_registry_mirror$' "$DEPLOY_INFRA_SH" | head -1 | cut -d: -f1)"
  assert_not_empty "start_registry_cache call site found" "$start_line"
  assert_not_empty "wire_node_registry_mirror call site found" "$wire_line"

  gate_line="$(grep -n '"${WITH_REGISTRY_CACHE}" == "true"' "$DEPLOY_INFRA_SH" \
    | awk -F: -v t="${start_line:-0}" '$1 < t { last = $1 } END { print last }')"
  assert_not_empty "a WITH_REGISTRY_CACHE gate precedes the call sites" "$gate_line"
}
