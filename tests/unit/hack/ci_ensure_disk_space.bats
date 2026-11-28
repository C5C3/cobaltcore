#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-ensure-disk-space.sh secures the free space an e2e job needs
# on the runner's Docker disk (#1618): it leaves a runner with enough free
# alone, prunes unused images and the build cache on one without, and fails
# before the job's image loads when even the prune leaves too little.
#
# The multinode chaos leg of run 42148206213 started with 43 GiB free, needed
# about 53, and died loading its last image into a worker with "no space left
# on device", fifteen minutes into the job and with no suite run. The stubs
# model the two facts the script acts on: df reports a free amount, and an
# image prune raises it by what the unused images held. A script that skips the
# measure, prunes on a runner with room to spare (and throws away the image
# cache the next jobs pull from), or touches containers or volumes (the job's
# own kind nodes) fails here.
#
# Usage: bin/bats tests/unit/hack/ci_ensure_disk_space.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

ENSURE_SH="$PROJECT_ROOT/hack/ci-ensure-disk-space.sh"

GIB=1048576

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_stubs <free-file>
# Writes df and docker stubs. <free-file> holds the free KiB df reports.
#
#   STUB_PRUNE_FREES_KIB   — KiB an image prune adds to the free space (0)
#   STUB_IMAGE_PRUNE_EXIT  — exit code of `docker image prune` (0)
#   STUB_BUILDER_PRUNE_EXIT — exit code of `docker builder prune` (0)
#   STUB_ROOT_DIR          — what `docker info` prints as DockerRootDir
write_stubs() {
  local free="$1"

  stub_script df <<STUB
# Test stub df — POSIX output for the one path asked, its free KiB from the
# state file. See write_stubs() in tests/unit/hack/ci_ensure_disk_space.bats.
avail="\$(cat "$free")"
echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
if [ "\$1" = -Ph ]; then
  echo "/dev/sda1 193G 150G \$((avail / $GIB))G 78% /"
else
  echo "/dev/sda1 202000000 158000000 \${avail} 78% /"
fi
STUB

  stub_script docker <<STUB
# Test stub docker — info, image prune and builder prune.
case "\$1 \$2" in
  "info --format")
    echo "\${STUB_ROOT_DIR:-/var/lib/docker}"
    ;;
  "image prune")
    if [ "\${STUB_IMAGE_PRUNE_EXIT:-0}" != 0 ]; then
      echo "Error response from daemon: a prune operation is already running" >&2
      exit "\${STUB_IMAGE_PRUNE_EXIT}"
    fi
    echo \$((\$(cat "$free") + \${STUB_PRUNE_FREES_KIB:-0})) >"$free"
    echo "Deleted Images:"
    echo "Total reclaimed space: 61.2GB"
    ;;
  "builder prune")
    if [ "\${STUB_BUILDER_PRUNE_EXIT:-0}" != 0 ]; then
      echo "ERROR: no builder found" >&2
      exit "\${STUB_BUILDER_PRUNE_EXIT}"
    fi
    echo "Total:	2.1GB"
    ;;
  *)
    echo "[docker-stub] unexpected invocation: \$*" >&2
    exit 64
    ;;
esac
exit 0
STUB
}

# new_case <free-gib> — Stubs whose df reports <free-gib> GiB free. It is
# called directly, not in $( ), because the first stub sets STUB_DIR.
new_case() {
  local tmp="$BATS_TEST_TMPDIR"
  echo $(($1 * GIB)) >"$tmp/free"
  write_stubs "$tmp/free"
}

# run_ensure [env assignments…] — Run the script under test with PATH
# led by the stubs. Echoes combined stdout/stderr; returns its exit code.
run_ensure() {
  (
    export PATH="$STUB_DIR/bin:/usr/bin:/bin"
    env -u DISK_SPACE_REQUIRED_GIB -u DISK_SPACE_PATH "$@" bash "$ENSURE_SH"
  ) 2>&1
}

# docker_calls — The docker invocations, one per line.
docker_calls() {
  stub_calls_matching '^docker '
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a runner with enough free keeps its images" {
  new_case 90
  run run_ensure DISK_SPACE_REQUIRED_GIB=75
  assert_eq "exits 0" "0" "$status"
  assert_contains "it reports the free space and the need" "$output" \
    "OK: /var/lib/docker has 90 GiB free, the job needs 75 GiB; nothing removed."
  assert_not_contains "it prunes nothing" "$(docker_calls)" "prune"
  assert_contains "it measures Docker's data root" "$(stub_calls)" "df -Pk /var/lib/docker"
}

@test "free space equal to the need is enough" {
  new_case 75
  run run_ensure DISK_SPACE_REQUIRED_GIB=75
  assert_eq "exits 0" "0" "$status"
  assert_not_contains "it prunes nothing" "$(docker_calls)" "prune"
}

@test "the runner of run 42148206213 (43 GiB free) prunes, then has room" {
  local calls
  new_case 43
  run run_ensure DISK_SPACE_REQUIRED_GIB=75 STUB_PRUNE_FREES_KIB=$((60 * GIB))
  assert_eq "exits 0" "0" "$status"
  calls="$(docker_calls)"
  assert_contains "it removes every image no container uses" "$calls" "docker image prune --all --force"
  assert_contains "and the build cache" "$calls" "docker builder prune --all --force"
  assert_contains "it says why it prunes" "$output" \
    "/var/lib/docker has 43 GiB free, the job needs 75 GiB: removing the images no container uses and the build cache."
  assert_contains "it prints what the prune reclaimed" "$output" "Total reclaimed space: 61.2GB"
  assert_contains "it measures again" "$output" \
    "OK: /var/lib/docker has 103 GiB free after the prune, the job needs 75 GiB."
  # The job's own kind nodes are containers, and a registry cache is a named
  # volume: neither may go.
  assert_not_contains "it removes no container" "$calls" "container"
  assert_not_contains "it removes no volume" "$calls" "volume"
  assert_not_contains "it runs no system prune" "$calls" "system"
  assert_not_contains "it removes nothing by hand" "$calls" "docker rm"
}

@test "a runner still short after the prune fails before the job loads anything" {
  new_case 43
  run run_ensure DISK_SPACE_REQUIRED_GIB=75 STUB_PRUNE_FREES_KIB=$((20 * GIB))
  assert_eq "exits 1" "1" "$status"
  assert_contains "it annotates the run with the numbers" "$output" \
    "::error::/var/lib/docker has 63 GiB free after removing every unused image and the build cache; the job needs 75 GiB"
}

@test "a failed image prune fails the script" {
  new_case 43
  run run_ensure DISK_SPACE_REQUIRED_GIB=75 STUB_IMAGE_PRUNE_EXIT=1
  assert_eq "exits 1" "1" "$status"
  assert_contains "it annotates the prune's error" "$output" "::error::docker image prune failed"
}

@test "a host without a builder still gets its images pruned" {
  new_case 43
  run run_ensure DISK_SPACE_REQUIRED_GIB=75 STUB_PRUNE_FREES_KIB=$((60 * GIB)) STUB_BUILDER_PRUNE_EXIT=1
  assert_eq "exits 0 on the image prune's space" "0" "$status"
  assert_contains "it logs the builder failure" "$output" "WARNING: docker builder prune failed, carrying on"
}

@test "the measured path is Docker's data root, or the override" {
  new_case 90
  run run_ensure DISK_SPACE_REQUIRED_GIB=75 STUB_ROOT_DIR=/srv/docker
  assert_contains "it reads DockerRootDir" "$(stub_calls)" "df -Pk /srv/docker"
  stub_calls_clear
  run run_ensure DISK_SPACE_REQUIRED_GIB=75 DISK_SPACE_PATH=/mnt
  assert_contains "DISK_SPACE_PATH wins" "$(stub_calls)" "df -Pk /mnt"
  assert_not_contains "and docker info is not asked" "$(docker_calls)" "docker info"
}

@test "a missing or malformed need exits 2 before any docker call" {
  local value
  new_case 10
  run run_ensure
  assert_eq "unset: exits 2" "2" "$status"
  assert_contains "unset: annotates the error" "$output" "::error::hack/ci-ensure-disk-space.sh: DISK_SPACE_REQUIRED_GIB must be a positive integer"
  for value in 0 abc 75G -5; do
    run run_ensure DISK_SPACE_REQUIRED_GIB="$value"
    soft assert_eq "'${value}': exits 2" "2" "$status"
  done
  assert_eq "no docker call was made" "" "$(docker_calls)"
}

@test "a df that prints no free space exits 2" {
  new_case 10
  echo "unknown" >"$BATS_TEST_TMPDIR/free"
  run run_ensure DISK_SPACE_REQUIRED_GIB=75
  assert_eq "exits 2" "2" "$status"
  assert_contains "it names the measure" "$output" "df on /var/lib/docker printed no free space"
  assert_not_contains "it prunes nothing" "$(docker_calls)" "prune"
}
