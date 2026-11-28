#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/gen-option-catalog.sh opens up its mktemp work directory before
# bind-mounting it into the service image. mktemp -d creates the directory
# 0700 for the invoking user, but oslo-config-generator reads /work as the
# image's non-root user; on a Linux bind mount that user cannot traverse a
# 0700 host directory, so gen.conf must be world-readable behind a
# world-searchable directory. Docker Desktop's file sharing masks this on
# macOS, which is why only CI saw the failure.
#
# The script is exercised with a recording docker stub prepended to PATH: at
# the moment of the first `docker run` the stub captures the permission bits
# of the mount source and of gen.conf inside it, then exits non-zero so the
# script stops there. No image is pulled and no container runs.
#
# Usage: bin/bats tests/unit/hack/gen_option_catalog_workdir_perms.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

GEN_CATALOG_SH="$PROJECT_ROOT/hack/gen-option-catalog.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# Declares the yq and docker stubs:
#   yq     — resolves any source-ref lookup to a fixed ref.
#   docker — `docker image inspect` succeeds so nothing is pulled;
#            `docker run` records `ls`-style permission strings of the -v
#            mount source and its gen.conf to $PERM_LOG, then exits 1 so the
#            script under test stops after the recording.
make_stubs() {
  stub_script yq <<'EOF'
echo "stable/2026.1"
EOF

  stub_script docker <<'EOF'
if [ "$1" = "image" ]; then
  exit 0
fi
if [ "$1" = "run" ]; then
  src=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "-v" ]; then
      src="${arg%%:*}"
    fi
    prev="$arg"
  done
  {
    echo "workdir $(ls -ld "$src" | cut -c1-10)"
    echo "genconf $(ls -l "$src/gen.conf" | cut -c1-10)"
  } >> "$PERM_LOG"
  exit 1
fi
exit 0
EOF
}

# run_script <perm-log>
# Runs gen-option-catalog.sh for keystone 2026.1 with the stubs active and a
# local SOURCE_DIR fixture (so no curl happens). The script is expected to
# exit non-zero because the docker stub aborts the generator run.
run_script() {
  local perm_log="$1"
  local src_dir
  src_dir="$(mktemp -d "$BATS_TEST_TMPDIR/src.XXXXXX")"
  make_stubs
  mkdir -p "$src_dir/config-generator"
  cat > "$src_dir/config-generator/keystone.conf" <<'EOF'
[DEFAULT]
namespace = keystone
EOF

  PERM_LOG="$perm_log" SOURCE_DIR="$src_dir" run with_stubs \
    bash "$GEN_CATALOG_SH" keystone 2026.1 ghcr.io/c5c3/keystone:test
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "bind-mounted work directory is world-searchable" {
  local perm_log
  perm_log="$(mktemp "$BATS_TEST_TMPDIR/perm.XXXXXX")"
  run_script "$perm_log"

  local dir_perm conf_perm
  dir_perm="$(awk '/^workdir /{print $2}' "$perm_log")"
  conf_perm="$(awk '/^genconf /{print $2}' "$perm_log")"

  assert_not_empty "docker stub recorded the mount source permissions" "$dir_perm"
  assert_eq "work directory grants other r-x" "r-x" "${dir_perm:7:3}"
  assert_eq "gen.conf grants other read" "r" "${conf_perm:7:1}"
}
