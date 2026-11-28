#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/teardown-infra.sh's registry pull-through cache handling (#564):
# a plain teardown LEAVES the caches running (deleting them defeats the
# survives-recreate purpose), and PURGE_REGISTRY_CACHE=true removes the labelled
# containers AND volumes.
#
# The BASH_SOURCE guard at the
# bottom of teardown-infra.sh keeps main() from auto-running when sourced, so
# purge_registry_cache is exercised in isolation against a recording docker stub.
#
# Usage: bin/bats tests/unit/hack/teardown_infra_registry_cache.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

TEARDOWN_SH="$PROJECT_ROOT/hack/teardown-infra.sh"

# make_docker_stub
# A recording docker stub. `ps -aq` / `volume ls -q` echo canned IDs
# so the purge path has something to remove; everything else exits 0.
make_docker_stub() {
  stub_script docker <<'STUB'
if [ "${1:-}" = "ps" ]; then echo "cid-dockerio cid-ghcr"; fi
if [ "${1:-}" = "volume" ] && [ "${2:-}" = "ls" ]; then echo "registry-cache-dockerio-data registry-cache-ghcr-data"; fi
exit 0
STUB
}

# ---------------------------------------------------------------------------
# Test 1: PURGE_REGISTRY_CACHE defaults to false and is preserved
# ---------------------------------------------------------------------------
@test "PURGE_REGISTRY_CACHE defaults to false" {
  local resolved
  resolved="$(
    unset PURGE_REGISTRY_CACHE
    # shellcheck source=/dev/null
    source "$TEARDOWN_SH"
    printf '%s' "${PURGE_REGISTRY_CACHE}"
  )"
  assert_eq "PURGE_REGISTRY_CACHE defaults to false" "false" "$resolved"
}

# ---------------------------------------------------------------------------
# Test 2: default teardown leaves the caches running (no docker removal)
# ---------------------------------------------------------------------------
@test "purge_registry_cache leaves the caches running by default" {
  make_docker_stub

  local out
  out="$( (
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    # shellcheck source=/dev/null
    source "$TEARDOWN_SH"
    PURGE_REGISTRY_CACHE=false purge_registry_cache
  ) 2>&1 )"

  assert_contains "log explains the caches are left running" "$out" "Leaving registry pull-through caches running"
  assert_eq "docker is never invoked on the default (non-purge) path" "" "$(stub_calls)"
}

# ---------------------------------------------------------------------------
# Test 3: PURGE_REGISTRY_CACHE=true removes labelled containers and volumes
# ---------------------------------------------------------------------------
@test "PURGE_REGISTRY_CACHE=true removes labelled containers and volumes" {
  make_docker_stub

  (
    PATH="$STUB_DIR/bin:$PATH"; export PATH
    # shellcheck source=/dev/null
    source "$TEARDOWN_SH"
    PURGE_REGISTRY_CACHE=true purge_registry_cache
  ) >/dev/null 2>&1

  local log
  log="$(stub_calls)"

  assert_contains "containers are looked up by the purge label" \
    "$log" "docker ps -aq --filter label=cobaltcore.registry-cache=true"
  assert_contains "volumes are looked up by the purge label" \
    "$log" "docker volume ls -q --filter label=cobaltcore.registry-cache=true"
  assert_contains "labelled containers are force-removed" \
    "$log" "docker rm -f cid-dockerio cid-ghcr"
  assert_contains "labelled volumes are removed" \
    "$log" "docker volume rm registry-cache-dockerio-data registry-cache-ghcr-data"
}

# ---------------------------------------------------------------------------
# Test 4: the purge is decoupled from the upstream set (label-based only)
# ---------------------------------------------------------------------------
@test "purge_registry_cache does not hard-code the upstream registry names" {
  # The teardown script must not enumerate the upstream table — it purges purely
  # by label so it never drifts from deploy-infra.sh's upstream set.
  assert_file_not_matches "teardown does not hard-code registry-1.docker.io" \
    "$TEARDOWN_SH" "registry-1.docker.io"
  assert_file_matches "teardown filters on the cobaltcore.registry-cache label" \
    "$TEARDOWN_SH" "label=cobaltcore.registry-cache=true"
}
