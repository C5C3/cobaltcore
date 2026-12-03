#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the mount guards of setup-secret-engines.sh and setup-auth.sh read the
# whole mount list before they decide whether a mount exists.
#
# Each guard once piped `jq -r 'keys[]'` straight into `grep -qx`. grep exits at
# its first match, and a jq that still has output to write then dies of SIGPIPE
# (exit 141), which pipefail turns into a false condition. jq 1.8 writes its
# first result before `kubectl exec` closes its output and the rest afterwards,
# so on a re-run the check of the mount that sorts first (barbican/ among the
# engines, approle/ among the auth mounts) reported that mount absent. The
# script then failed on an enable OpenBao refuses: "path is already in use".
#
# CI runs jq 1.7, which writes all of its output when it exits, so the race
# never shows there. The jq on PATH in these tests is therefore a shim: it runs
# the real jq and delivers its output the way jq 1.8 does, the first line at
# once and the rest after a pause. The filtering is still the real jq's. A guard
# that reads the whole list passes whatever the timing; a guard that stops at
# the first match fails here on any jq.
#
# Usage: bin/bats tests/unit/deploy/openbao_mount_guard.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

ENGINES_SCRIPT="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/setup-secret-engines.sh"
AUTH_SCRIPT="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/setup-auth.sh"

# The engine and auth maps of an instance both scripts have already run
# against: every mount they enable, plus the ones OpenBao always carries.
ENGINES_BOOTSTRAPPED='{"barbican/":{},"cubbyhole/":{},"database/mariadb/":{},"identity/":{},"kv-v2/":{},"pki/":{},"sys/":{}}'
AUTH_BOOTSTRAPPED='{"approle/":{},"kubernetes/control-plane/":{},"kubernetes/hypervisor/":{},"kubernetes/management/":{},"kubernetes/storage/":{},"token/":{}}'

# Resolved before any stub directory goes onto PATH, so the shim never finds
# itself.
REAL_JQ="$(command -v jq || true)"

# The answer of an enable: OpenBao's refusal of a path that is already mounted.
ENABLE_REFUSED='path=""
for arg in "$@"; do
  case "$arg" in
    -path=*) path="${arg#-path=}" ;;
  esac
done
printf "Error enabling: Error making API request.\n\nCode: 400. Errors:\n\n* path is already in use at %s/\n" "$path" >&2
exit 2'

# make_stubs
# Declares two fakes:
#
#   - kubectl records every invocation; stub_calls kubectl prints them.
#     `bao secrets list` and `bao auth list` answer the bootstrapped maps
#     above, which make_stubs writes to $STUB_DIR/state/engines.json and
#     $STUB_DIR/state/auth.json. An enable is refused the way OpenBao refuses
#     one on a path that is already mounted, since every mount either script
#     enables is in those maps. Everything else (tunes, config and role
#     writes) answers exit 0.
#   - jq runs $REAL_JQ and writes its first output line, waits, and writes the
#     rest: the write pattern of jq 1.8 behind a `kubectl exec`.
make_stubs() {
  stub_on kubectl '*'
  printf '%s\n' "$ENGINES_BOOTSTRAPPED" >"$STUB_DIR/state/engines.json"
  printf '%s\n' "$AUTH_BOOTSTRAPPED" >"$STUB_DIR/state/auth.json"
  stub_on kubectl '*bao secrets list*' --exec 'cat "$STUB_DIR/state/engines.json"'
  stub_on kubectl '*bao auth list*' --exec 'cat "$STUB_DIR/state/auth.json"'
  stub_on kubectl '*bao secrets enable*' --exec "$ENABLE_REFUSED"
  stub_on kubectl '*bao auth enable*' --exec "$ENABLE_REFUSED"

  stub_script jq <<'STUB'
out="$("$REAL_JQ" "$@")" || exit
[[ -n "$out" ]] || exit 0
printf '%s\n' "${out%%$'\n'*}"
[[ "$out" == *$'\n'* ]] || exit 0
sleep 0.2
printf '%s\n' "${out#*$'\n'}"
STUB
}

# run_bootstrap <script>
# Runs a bootstrap script with the fakes in front of PATH. Prints the combined
# stdout/stderr; returns the script's exit code.
run_bootstrap() {
  with_stubs env BAO_TOKEN="dummy-token" REAL_JQ="$REAL_JQ" bash "$1" 2>&1
}

setup() {
  require_tool jq
}

# ---------------------------------------------------------------------------
# Test: a re-run of the engine setup skips every mounted engine
# ---------------------------------------------------------------------------
@test "setup-secret-engines.sh re-run skips every engine that is already mounted" {
  make_stubs

  local calls
  run run_bootstrap "$ENGINES_SCRIPT"
  calls="$(stub_calls kubectl)"

  assert_eq "the re-run succeeds" "0" "$status"
  assert_not_contains "no engine is enabled a second time" \
    "$calls" "bao secrets enable"
  assert_contains "barbican/, the first mount in the list, is found" \
    "$output" "Secret engine already enabled at barbican/."
  assert_contains "the run reports success" "$output" "=== Done ==="
}

# ---------------------------------------------------------------------------
# Test: a re-run of the auth setup skips every mounted auth method
# ---------------------------------------------------------------------------
@test "setup-auth.sh re-run skips every auth mount that is already enabled" {
  make_stubs

  local calls
  run run_bootstrap "$AUTH_SCRIPT"
  calls="$(stub_calls kubectl)"

  assert_eq "the re-run succeeds" "0" "$status"
  assert_not_contains "no auth method is enabled a second time" \
    "$calls" "bao auth enable"
  assert_contains "approle/, the first mount in the list, is found" \
    "$output" "Auth mount 'approle/' already enabled"
  assert_contains "the kubernetes mounts are found" \
    "$output" "Auth mount 'kubernetes/control-plane/' already enabled"
  assert_contains "the run reports success" "$output" "=== Done ==="
}

# ---------------------------------------------------------------------------
# Test: an unreadable auth list stops the auth setup before any enable
# ---------------------------------------------------------------------------
# A list the script cannot read says nothing about which mounts exist. Reading
# it as empty would send an enable for every mount to an OpenBao that may
# already have them.
@test "setup-auth.sh stops before any enable when the auth list cannot be read" {
  make_stubs

  local calls
  # Every call fails the way a dropped `kubectl exec` does.
  stub_on kubectl '*' --err 'error: unable to upgrade connection: container not found ("openbao")' --rc 1
  run run_bootstrap "$AUTH_SCRIPT"
  calls="$(stub_calls kubectl)"

  assert_nonzero_exit "the script exits non-zero" "$status"
  assert_contains "the failure names the list it could not read" \
    "$output" "ERROR: could not list the auth mounts"
  assert_not_contains "no auth method is enabled" "$calls" "bao auth enable"
  assert_not_contains "the run does not report success" "$output" "=== Done ==="
}
