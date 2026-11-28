#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/install-test-deps.sh gates install_flux behind WITH_FLUX_CLI
# after the FluxInstance bootstrap migration
#   - Default run (WITH_FLUX_CLI unset) skips install_flux entirely.
#   - WITH_FLUX_CLI=true invokes install_flux and reaches verify_sha256.
#
# Usage: bin/bats tests/unit/hack/install_test_deps_optional_flux.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

INSTALL_SCRIPT="$PROJECT_ROOT/hack/install-test-deps.sh"

# ---------------------------------------------------------------------------
# Platform detection — mirrors install-test-deps.sh detect_platform so the
# test can look up the matching pinned hash for the current machine.
# ---------------------------------------------------------------------------
detect_test_platform() {
  local uname_os uname_arch
  uname_os="$(uname -s)"
  uname_arch="$(uname -m)"
  case "$uname_os" in
    Linux)  TEST_OS="linux" ;;
    Darwin) TEST_OS="darwin" ;;
    *)      TEST_OS="unsupported" ;;
  esac
  case "$uname_arch" in
    x86_64)          TEST_ARCH="amd64" ;;
    aarch64 | arm64) TEST_ARCH="arm64" ;;
    *)               TEST_ARCH="unsupported" ;;
  esac
}

# extract_pinned_hash <tool> — returns the FOO_SHA256_<os>_<arch> constant
# from install-test-deps.sh for the current platform.
extract_pinned_hash() {
  local tool="$1"
  local var="${tool}_SHA256_${TEST_OS}_${TEST_ARCH}"
  awk -F'"' -v v="$var" '$0 ~ "^" v "=" {print $2; exit}' "$INSTALL_SCRIPT"
}

# extract_pinned_version <tool> — returns the FOO_VERSION constant from
# install-test-deps.sh. The version stubs and the expected log lines read the
# pins from there, as the hashes above do, so a version bump in the script does
# not also have to be repeated in this test.
extract_pinned_version() {
  local var="${1}_VERSION"
  awk -F'"' -v v="$var" '$0 ~ "^" v "=" {print $2; exit}' "$INSTALL_SCRIPT"
}

setup_file() {
  detect_test_platform
  export TEST_OS TEST_ARCH
  CHAINSAW_PIN="$(extract_pinned_version CHAINSAW)"
  FLUX_PIN="$(extract_pinned_version FLUX)"
  KIND_PIN="$(extract_pinned_version KIND)"
  KUBECTL_PIN="$(extract_pinned_version KUBECTL)"
  export CHAINSAW_PIN FLUX_PIN KIND_PIN KUBECTL_PIN
}

setup() {
  if [[ "$TEST_OS" == "unsupported" || "$TEST_ARCH" == "unsupported" ]]; then
    skip "unsupported test platform ($TEST_OS/$TEST_ARCH)"
  fi
}

# ---------------------------------------------------------------------------
# Stub factory: declares fakes for curl / tar / sha256sum that
# let install_flux reach `install` without touching the network.
#
# Env contract:
#   STUB_FLUX_HASH  — hash the sha256sum stub echoes (must match the pinned
#                     FLUX_SHA256 value for the current OS/ARCH).
# ---------------------------------------------------------------------------
install_stubs() {
  # curl -fsSL <url> -o <path> → create an empty file at <path>.
  stub_script curl <<'STUB'
target=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -o) target="$2"; shift 2 ;;
    *)  shift ;;
  esac
done
if [[ -n "$target" ]]; then
  : >"$target"
fi
exit 0
STUB

  # tar -xzf <archive> -C <dir> <name> → touch <dir>/<name>, executable.
  stub_script tar <<'STUB'
c_dir=""
positional=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    -C)    c_dir="$2"; shift 2 ;;
    -xzf)  shift 2 ;;
    -*)    shift ;;
    *)     positional+=("$1"); shift ;;
  esac
done
for name in "${positional[@]}"; do
  : >"$c_dir/$name"
  chmod +x "$c_dir/$name"
done
exit 0
STUB

  # sha256sum <file> → prints "<STUB_FLUX_HASH>  <file>" so verify_sha256
  # compares equal to the pinned hash fed into it.
  stub_script sha256sum <<STUB
printf '%s  %s\n' "${STUB_FLUX_HASH}" "\$1"
exit 0
STUB
}

# Populate <dir> with "already installed" binaries for chainsaw/kind/kubectl
# so their install_* functions short-circuit and never hit our stubs with the
# wrong pinned hash. Flux is deliberately NOT populated: the tests that want
# to exercise the full install_flux code path (download + verify_sha256 +
# install) leave $dir/flux absent.
# The script calls these binaries by their path in <dir>. kubectl answers by a
# rule, so its fake is linked into <dir>.
prepopulate_non_flux_tools() {
  local dir="$1"
  mkdir -p "$dir"
  cat >"$dir/chainsaw" <<STUB
#!/bin/bash
echo "${CHAINSAW_PIN}"
STUB
  cat >"$dir/kind" <<STUB
#!/bin/bash
echo "kind ${KIND_PIN} go1.23.0 linux/amd64"
STUB
  stub_on kubectl '*' --out "Client Version: ${KUBECTL_PIN}"
  ln -s "$STUB_DIR/bin/kubectl" "$dir/kubectl"
  chmod +x "$dir/chainsaw" "$dir/kind"
}

# Populate <dir>/flux with a stub whose `version --client` output matches the
# pinned FLUX_VERSION, so install_flux's "already installed" short-circuit
# branch fires. Used by test 3 to cover the branch that
# tests 1 and 2 deliberately skip.
prepopulate_flux_with_correct_version() {
  local dir="$1"
  mkdir -p "$dir"
  cat >"$dir/flux" <<STUB
#!/bin/bash
# Mirror \`flux version --client\` output shape closely enough for the
# grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1 extractor in install_flux.
echo "flux: v${FLUX_PIN}"
STUB
  chmod +x "$dir/flux"
}

# Run install-test-deps.sh in a fresh subshell with a controlled INSTALL_DIR,
# stubbed network commands on PATH, and the given WITH_FLUX_CLI value.
#
# Usage: run_install_script <install_dir> [with_flux_cli]
run_install_script() {
  local install_dir="$1"
  local with_flux="${2-}"

  if [[ $# -ge 2 ]]; then
    INSTALL_DIR="$install_dir" \
      WITH_FLUX_CLI="$with_flux" \
      with_stubs bash "$INSTALL_SCRIPT" 2>&1
  else
    INSTALL_DIR="$install_dir" \
      with_stubs bash "$INSTALL_SCRIPT" 2>&1
  fi
}

# ---------------------------------------------------------------------------
# Test 1: default run — WITH_FLUX_CLI unset → install_flux is not invoked.
#
# ---------------------------------------------------------------------------
@test "default run skips install_flux" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  STUB_FLUX_HASH="$(extract_pinned_hash FLUX)"
  export STUB_FLUX_HASH

  install_stubs
  prepopulate_non_flux_tools "$tmp/install"

  run run_install_script "$tmp/install"

  assert_eq "install-test-deps.sh exits 0 with WITH_FLUX_CLI unset" "0" "$status"
  # install_flux must not run — neither the "Installing" branch nor the
  # "already installed" short-circuit should appear.
  assert_not_contains "no 'Installing flux' log line" "$output" "Installing flux"
  assert_not_contains "no 'flux ... already installed' log line" "$output" "flux ${FLUX_PIN} already installed"
  # Other installers still run (they short-circuit on the pre-populated stubs).
  assert_contains "install_chainsaw still runs" "$output" "chainsaw ${CHAINSAW_PIN} already installed"
  assert_contains "install_kind still runs" "$output" "kind ${KIND_PIN} already installed"
  assert_contains "install_kubectl still runs" "$output" "kubectl ${KUBECTL_PIN} already installed"
  # Script did not abort before "=== Done ===".
  assert_contains "script reached Done" "$output" "=== Done ==="
}

# ---------------------------------------------------------------------------
# Test 2: WITH_FLUX_CLI=true — install_flux runs end-to-end and verify_sha256
# is invoked (observed via its success log line).
# ---------------------------------------------------------------------------
@test "WITH_FLUX_CLI=true invokes install_flux and verify_sha256" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  STUB_FLUX_HASH="$(extract_pinned_hash FLUX)"
  export STUB_FLUX_HASH

  install_stubs
  prepopulate_non_flux_tools "$tmp/install"

  run run_install_script "$tmp/install" "true"

  assert_eq "install-test-deps.sh exits 0 with WITH_FLUX_CLI=true" "0" "$status"
  # install_flux ran: network download log line present.
  assert_contains "install_flux was invoked" "$output" "Installing flux ${FLUX_PIN}"
  # verify_sha256 ran and succeeded (signature: "SHA256 checksum verified.").
  assert_contains "verify_sha256 was invoked" "$output" "SHA256 checksum verified."
  # Final install log line from install_flux.
  assert_contains "install_flux completed" "$output" "flux ${FLUX_PIN} installed to"
  # Binary actually landed in INSTALL_DIR.
  if [[ -x "$tmp/install/flux" ]]; then
    check_passed "flux binary installed under INSTALL_DIR"
  else
    fail "flux binary not installed under INSTALL_DIR"
  fi
}

# ---------------------------------------------------------------------------
# Test 3: WITH_FLUX_CLI=true with a pre-populated flux binary at the correct
# version — install_flux short-circuits (no download, no verify_sha256).
# This complements test 2, which forces the full install path by leaving
# $tmp/install/flux absent. Together they cover both branches of the
# version-check guard in install_flux.
# ---------------------------------------------------------------------------
@test "WITH_FLUX_CLI=true short-circuits when flux is already installed" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  STUB_FLUX_HASH="$(extract_pinned_hash FLUX)"
  export STUB_FLUX_HASH

  install_stubs
  prepopulate_non_flux_tools "$tmp/install"
  prepopulate_flux_with_correct_version "$tmp/install"

  run run_install_script "$tmp/install" "true"

  assert_eq "install-test-deps.sh exits 0 with flux pre-installed" "0" "$status"
  # Short-circuit log line from install_flux is emitted.
  assert_contains "short-circuit log line appears" "$output" "flux ${FLUX_PIN} already installed"
  # The download + verify branches must NOT have run.
  assert_not_contains "no 'Installing flux' log line" "$output" "Installing flux ${FLUX_PIN}"
  assert_not_contains "no 'SHA256 checksum verified.' log line" "$output" "SHA256 checksum verified."
  # Script still reaches Done.
  assert_contains "script reached Done" "$output" "=== Done ==="
}
