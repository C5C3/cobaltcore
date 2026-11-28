#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/deploy-infra.sh `render_kind_config` honours the KIND_HOST_PORT
# override and falls back to the checked-in kind-config.yaml verbatim when the
# override is unset.
#
# Sources deploy-infra.sh and invokes the function in a subshell so we can
# assert against the rendered tempfile without spinning up an actual cluster.
# Skipped when `yq` is not installed (the override path requires it).
#
# Usage: bin/bats tests/unit/hack/deploy_infra_kind_host_port.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_INFRA_SH="$PROJECT_ROOT/hack/deploy-infra.sh"
KIND_CONFIG_FILE="$PROJECT_ROOT/hack/kind-config.yaml"

# Source the script and call render_kind_config in a subshell with the given
# KIND_HOST_PORT, writing to <tmp>/rendered.yaml. Echoes combined output and
# returns the function's exit status. Subshell isolates env mutations and
# prevents the script's `main` from running (the BASH_SOURCE guard at the
# bottom of deploy-infra.sh skips main when sourced).
run_render() {
  local out_path="$1"
  local kind_host_port="$2"
  (
    export KIND_HOST_PORT="${kind_host_port}"
    # shellcheck source=/dev/null
    source "$DEPLOY_INFRA_SH"
    render_kind_config "${out_path}"
  ) 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: default (KIND_HOST_PORT=443) copies the file verbatim — byte-equal.
# This guarantees the CI baseline (Linux + rootful Docker) sees no behaviour
# change when no override is set.
# ---------------------------------------------------------------------------
@test "render_kind_config with KIND_HOST_PORT=443 produces a byte-equal copy" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  local out="$tmp/rendered.yaml"
  run run_render "$out" "443"

  assert_eq "render_kind_config exits 0 with default port" "0" "$status"

  if [[ ! -f "$out" ]]; then
    echo "output was: $output"
    fail "render_kind_config did not produce the output file"
  fi

  if cmp -s "$out" "$KIND_CONFIG_FILE"; then
    check_passed "rendered file is byte-equal to hack/kind-config.yaml"
  else
    diff "$KIND_CONFIG_FILE" "$out" | head -20
    fail "rendered file differs from hack/kind-config.yaml"
  fi
}

# ---------------------------------------------------------------------------
# Test 2: override (KIND_HOST_PORT=8443) rewrites only the hostPort field;
# containerPort, protocol, and listenAddress stay intact.
# ---------------------------------------------------------------------------
@test "render_kind_config with KIND_HOST_PORT=8443 rewrites only hostPort" {
  require_tool yq

  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  local out="$tmp/rendered.yaml"
  run run_render "$out" "8443"

  assert_eq "render_kind_config exits 0 with override port" "0" "$status"

  if [[ ! -f "$out" ]]; then
    echo "output was: $output"
    fail "render_kind_config did not produce the output file"
  fi

  # The selector keys on hostPort==8443 (the override value) so we re-find
  # the entry that previously matched 443 and verify the sibling fields.
  local mapping
  mapping="$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 8443)' "$out")"
  if [[ -z "$mapping" ]]; then
    fail "no extraPortMappings entry with hostPort=8443 in rendered output"
  fi

  assert_eq "rendered hostPort is 8443" \
    "8443" \
    "$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 8443) | .hostPort' "$out")"

  assert_eq "containerPort still 31443 after override" \
    "31443" \
    "$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 8443) | .containerPort' "$out")"

  assert_eq "protocol still TCP after override" \
    "TCP" \
    "$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 8443) | .protocol' "$out")"

  assert_eq "listenAddress still 127.0.0.1 after override" \
    "127.0.0.1" \
    "$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 8443) | .listenAddress' "$out")"

  # The original hostPort=443 entry must be gone (otherwise both ports would
  # bind, and one of them — the privileged one — would re-trigger the
  # original failure on hosts that need the override).
  local count_443
  count_443="$(yq -r '[.nodes[0].extraPortMappings[] | select(.hostPort == 443)] | length' "$out")"
  assert_eq "no leftover hostPort=443 entry after override" "0" "$count_443"
}

# ---------------------------------------------------------------------------
# Test 3: invalid KIND_HOST_PORT values are rejected with a clear error
# before kind ever runs. Catches typos like `KIND_HOST_PORT=eightthousand`.
# ---------------------------------------------------------------------------
@test "render_kind_config rejects non-numeric and out-of-range ports" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  local out="$tmp/rendered.yaml"

  run run_render "$out" "not-a-port"
  assert_nonzero_exit "non-numeric KIND_HOST_PORT exits non-zero" "$status"
  assert_contains "non-numeric error message surfaces the offending value" \
    "$output" "KIND_HOST_PORT='not-a-port'"

  run run_render "$out" "65536"
  assert_nonzero_exit "out-of-range KIND_HOST_PORT exits non-zero" "$status"

  run run_render "$out" "0"
  assert_nonzero_exit "KIND_HOST_PORT=0 exits non-zero" "$status"
}

# ---------------------------------------------------------------------------
# Test 4: main() wires the rendered tempfile into `kind create cluster`
# and references the KIND_HOST_PORT env var in its log preamble. Static
# text checks keep this independent of stub plumbing.
# ---------------------------------------------------------------------------
@test "main() invokes render_kind_config and references KIND_HOST_PORT" {
  assert_file_matches "render_kind_config is called from main()" \
    "$DEPLOY_INFRA_SH" "render_kind_config "
  # Match the unique tempfile variable rather than the leading `--config`
  # flag, since BSD grep parses `--…` as an option.
  assert_file_matches "kind create cluster consumes the rendered tempfile" \
    "$DEPLOY_INFRA_SH" 'kind_cfg'
  assert_file_matches "KIND_HOST_PORT is documented in the log preamble" \
    "$DEPLOY_INFRA_SH" "KIND_HOST_PORT"
}

# ---------------------------------------------------------------------------
# Test 5: the override path rejects a yq that is not mikefarah/yq v4.40.1 or
# newer before it rewrites anything.
# ---------------------------------------------------------------------------
@test "render_kind_config with KIND_HOST_PORT=8443 rejects a yq that is not mikefarah/yq v4.40.1 or newer" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  # The jq wrapper Debian packages as yq: it hands the expression to jq, which
  # does not know strenv.
  stub_script yq <<'STUB'
if [ "$1" = "--version" ]; then
  echo "yq 3.4.3"
  exit 0
fi
echo "jq: error: strenv/1 is not defined at <top-level>, line 1:" >&2
exit 3
STUB

  local out="$tmp/rendered.yaml"
  run with_stubs run_render "$out" "8443"

  assert_nonzero_exit "render_kind_config exits non-zero with the jq wrapper" "$status"
  assert_contains "names the yq it wants" "$output" "is not mikefarah/yq v4.40.1 or newer"
  assert_contains "names the yq it found" "$output" "yq --version: yq 3.4.3"
  assert_eq "no config is rendered" "absent" \
    "$([[ -e "$out" ]] && echo present || echo absent)"
}
