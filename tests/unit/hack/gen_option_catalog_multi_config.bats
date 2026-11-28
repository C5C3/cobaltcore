#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/gen-option-catalog.sh unions the namespace lines of every
# generator config a service maps to. neutron splits its options across
# per-process generator files, so its catalog is built from three of them and
# the oslo.log namespace all three list must reach the generator once. A
# service that maps to a single path yields a generator config holding the
# [DEFAULT] header and that file's namespace lines only. The deduplicated
# union is also what the DROP_NAMESPACES filter consumes, so barbican's kmip
# entry is checked here too.
#
# The script is exercised with a recording docker stub prepended to PATH: at
# the moment of the first `docker run` the stub copies gen.conf out of the
# bind-mount source, then exits non-zero so the script stops there. No image is
# pulled and no container runs.
#
# Usage: bin/bats tests/unit/hack/gen_option_catalog_multi_config.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

GEN_CATALOG_SH="$PROJECT_ROOT/hack/gen-option-catalog.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# fail_mktemp
# Records a failed `mktemp -d` as a test failure and returns 1, which ends the
# test. errexit does not apply before the || at its calls, so without that 1 the
# failure would continue with an empty directory name: the test bodies build
# absolute paths from it (writing the fixtures into /). The definition is
# indented because native_form.bats rejects its name at column 0.
 fail_mktemp() {
  fail "mktemp -d could not create a scratch directory"
}

# require_gen_conf <gen_conf>
# Fails the test when the docker stub never recorded a generator config. On a
# missing file, an unguarded read fails a check about output that
# was never produced and points a debugger at the wrong pipeline stage.
require_gen_conf() {
  local gen_conf="$1"
  [ -f "$gen_conf" ] && return 0
  fail "the docker stub never recorded a generator config"
}

# make_stubs
# Declares the yq and docker stubs:
#   yq     — resolves any source-ref lookup to a fixed ref.
#   docker — `docker image inspect` succeeds so nothing is pulled;
#            `docker run` copies the gen.conf from the -v mount source to
#            $GEN_CONF_LOG, then exits 1 so the script under test stops after
#            the recording.
make_stubs() {
  stub_script yq <<'EOF'
echo "27.0.3"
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
  cp "$src/gen.conf" "$GEN_CONF_LOG"
  exit 1
fi
exit 0
EOF
}

# make_neutron_source <dir>
# Writes the three per-process generator configs the neutron catalog unions
# into a SOURCE_DIR fixture, each listing the shared oslo.log namespace.
make_neutron_source() {
  local dir="$1"
  mkdir -p "$dir/etc/oslo-config-generator"

  cat > "$dir/etc/oslo-config-generator/neutron.conf" <<'EOF'
[DEFAULT]
output_file = etc/neutron.conf.sample
wrap_width = 79
namespace = neutron
namespace = oslo.log
EOF

  cat > "$dir/etc/oslo-config-generator/ml2_conf.ini" <<'EOF'
[DEFAULT]
namespace = neutron.ml2
namespace = oslo.log
EOF

  cat > "$dir/etc/oslo-config-generator/neutron_ovn_metadata_agent.ini" <<'EOF'
[DEFAULT]
namespace = neutron.ovn.metadata.agent
namespace = oslo.log
EOF
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "neutron unions the namespaces of its three generator configs" {
  local src_dir log_dir gen_conf
  src_dir="$(mktemp -d "$BATS_TEST_TMPDIR/src.XXXXXX")" || fail_mktemp
  log_dir="$(mktemp -d "$BATS_TEST_TMPDIR/log.XXXXXX")" || fail_mktemp
  gen_conf="$log_dir/gen.conf"
  make_stubs
  make_neutron_source "$src_dir"

  GEN_CONF_LOG="$gen_conf" SOURCE_DIR="$src_dir" run with_stubs \
    bash "$GEN_CATALOG_SH" neutron 2026.1 ghcr.io/c5c3/neutron:test

  require_gen_conf "$gen_conf"
  assert_eq "the generator config opens with the [DEFAULT] header" \
    "[DEFAULT]" "$(head -n 1 "$gen_conf")"
  assert_eq "the namespaces are the first-seen union of the three files" \
    "namespace = neutron,namespace = oslo.log,namespace = neutron.ml2,namespace = neutron.ovn.metadata.agent" \
    "$(grep '^namespace' "$gen_conf" | paste -sd, -)"
  assert_eq "the shared oslo.log namespace is kept once" \
    "1" "$(grep -c 'oslo.log' "$gen_conf")"
  assert_file_not_matches "output_file is dropped" "$gen_conf" "output_file"
  assert_file_not_matches "wrap_width is dropped" "$gen_conf" "wrap_width"
}

@test "a generator config missing from SOURCE_DIR fails before docker" {
  local src_dir log_dir gen_conf docker_ran
  src_dir="$(mktemp -d "$BATS_TEST_TMPDIR/src.XXXXXX")" || fail_mktemp
  log_dir="$(mktemp -d "$BATS_TEST_TMPDIR/log.XXXXXX")" || fail_mktemp
  gen_conf="$log_dir/gen.conf"
  make_stubs
  make_neutron_source "$src_dir"
  rm "$src_dir/etc/oslo-config-generator/ml2_conf.ini"

  GEN_CONF_LOG="$gen_conf" SOURCE_DIR="$src_dir" run --separate-stderr with_stubs \
    bash "$GEN_CATALOG_SH" neutron 2026.1 ghcr.io/c5c3/neutron:test
  docker_ran="no"
  [ -e "$gen_conf" ] && docker_ran="yes"

  assert_nonzero_exit "the incomplete source tree is rejected" "$status"
  assert_eq "the script exits 1" "1" "$status"
  assert_contains "stderr reports the missing generator config" \
    "$stderr" "generator config not found:"
  assert_contains "stderr names the path that is missing" \
    "$stderr" "$src_dir/etc/oslo-config-generator/ml2_conf.ini"
  assert_eq "docker is never invoked" "no" "$docker_ran"
}

@test "a service mapped to one generator config keeps its own namespaces" {
  local src_dir log_dir gen_conf expected
  src_dir="$(mktemp -d "$BATS_TEST_TMPDIR/src.XXXXXX")" || fail_mktemp
  log_dir="$(mktemp -d "$BATS_TEST_TMPDIR/log.XXXXXX")" || fail_mktemp
  gen_conf="$log_dir/gen.conf"
  make_stubs
  mkdir -p "$src_dir/config-generator"
  cat > "$src_dir/config-generator/keystone.conf" <<'EOF'
[DEFAULT]
namespace = keystone
EOF

  GEN_CONF_LOG="$gen_conf" SOURCE_DIR="$src_dir" run with_stubs \
    bash "$GEN_CATALOG_SH" keystone 2026.1 ghcr.io/c5c3/keystone:test

  require_gen_conf "$gen_conf"
  expected="$(printf '[DEFAULT]\nnamespace = keystone\n')"
  assert_eq "the generator config holds the header and the one namespace" \
    "$expected" "$(cat "$gen_conf")"
}

@test "a DROP_NAMESPACES entry is removed from the generator config" {
  # barbican is the only service with a DROP_NAMESPACES entry: it registers
  # its kmip secret store unconditionally while the image ships no pykmip, and
  # a namespace the image cannot import aborts the whole generator run. The
  # filter reads the deduplicated namespace union, so a later edit to that
  # pipeline can silently stop dropping the entry.
  local src_dir log_dir gen_conf
  src_dir="$(mktemp -d "$BATS_TEST_TMPDIR/src.XXXXXX")" || fail_mktemp
  log_dir="$(mktemp -d "$BATS_TEST_TMPDIR/log.XXXXXX")" || fail_mktemp
  gen_conf="$log_dir/gen.conf"
  make_stubs
  mkdir -p "$src_dir/etc/oslo-config-generator"
  cat > "$src_dir/etc/oslo-config-generator/barbican.conf" <<'EOF'
[DEFAULT]
namespace = barbican.common.config
namespace = barbican.plugin.secret_store.kmip
namespace = oslo.log
EOF

  GEN_CONF_LOG="$gen_conf" SOURCE_DIR="$src_dir" run with_stubs \
    bash "$GEN_CATALOG_SH" barbican 2026.1 ghcr.io/c5c3/barbican:test

  require_gen_conf "$gen_conf"
  assert_file_not_matches "the kmip namespace is dropped" "$gen_conf" "kmip"
  assert_eq "the surviving namespaces keep their order" \
    "namespace = barbican.common.config,namespace = oslo.log" \
    "$(grep '^namespace' "$gen_conf" | paste -sd, -)"
}
