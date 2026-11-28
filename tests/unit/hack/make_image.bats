#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the `make image` recipe: it needs OPERATOR, builds the flake
# attribute <op>-operator-image, streams the image into `docker load` and tags
# <op>-operator:latest, the name and tag nix/lib/operator-image.nix gives the
# image, as IMG. A failed nix build ends the target with a non-zero exit and
# runs no docker at all.
#
# Stub nix and docker commands first on PATH log their arguments: nix prints
# the path of a stream script that writes "stream", or fails like nix when
# NIX_STUB_FAIL is set; docker logs what `docker load` reads.
#
# Lives under tests/unit/hack/ beside the other tests of Makefile targets.
#
# Usage: bin/bats tests/unit/hack/make_image.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

setup() {
  require_tool make

  TMP_DIR="$BATS_TEST_TMPDIR"
  export STREAM="$TMP_DIR/stream"

  stub_script nix <<'EOF'
if [ -n "${NIX_STUB_FAIL:-}" ]; then
  echo "error: flake 'git+file:///src' does not provide attribute 'packages.x86_64-linux.nope-operator-image'" >&2
  exit 1
fi
printf '#!/bin/sh\necho stream\n' >"$STREAM"
chmod +x "$STREAM"
echo "$STREAM"
EOF

  stub_script docker <<'EOF'
if [ "$1" = load ]; then
  echo "load read: $(cat)" >>"$STUB_DIR/calls/docker"
fi
EOF
}

# run_make [make args...] runs `make image` of the repository with the stubs
# first on PATH and fresh logs. Stores the combined output in OUTPUT and the
# exit status in RC.
run_make() {
  stub_calls_clear
  RC=0
  OUTPUT=$(PATH="$STUB_DIR/bin:/usr/bin:/bin" make --no-print-directory -C "$PROJECT_ROOT" image "$@" 2>&1) || RC=$?
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "make image without OPERATOR fails before anything runs" {
  run_make
  assert_nonzero_exit "make image exits non-zero" "$RC"
  assert_contains "the message names the usage" "$OUTPUT" \
    "image requires OPERATOR, e.g. make image OPERATOR=keystone"
  assert_eq "nix was not called" "" "$(stub_calls nix)"
}

@test "make image builds the flake attribute, loads its stream and tags it IMG" {
  run_make OPERATOR=keystone
  [ "$RC" -eq 0 ] || echo "$OUTPUT"
  assert_eq "make image exits 0" "0" "$RC"
  assert_eq "nix builds the operator's image attribute" \
    "build --no-link --print-out-paths .#keystone-operator-image" "$(stub_calls nix)"
  assert_eq "docker loads the stream, then tags the loaded image with the default IMG" \
    "load
load read: stream
tag keystone-operator:latest ghcr.io/c5c3/keystone-operator:latest" "$(stub_calls docker)"

  run_make OPERATOR=keystone IMG=ghcr.io/c5c3/keystone-operator:dev
  assert_contains "a given IMG is the tag" "$(stub_calls docker)" \
    "tag keystone-operator:latest ghcr.io/c5c3/keystone-operator:dev"
}

@test "a failed nix build fails make image with nix's error and runs no docker" {
  NIX_STUB_FAIL=1 run_make OPERATOR=nope
  assert_nonzero_exit "make image exits non-zero" "$RC"
  assert_contains "nix's error is shown" "$OUTPUT" "does not provide attribute"
  assert_eq "docker was not called" "" "$(stub_calls docker)"
}

@test "the image the recipe tags is the name and tag nix/lib/operator-image.nix gives the image" {
  local expr="$PROJECT_ROOT/nix/lib/operator-image.nix"
  assert_file_contains_fixed "the image is named <op>-operator" "$expr" 'name = "${name}-operator";'
  assert_file_contains_fixed "the image is tagged latest" "$expr" 'tag = "latest";'
}
