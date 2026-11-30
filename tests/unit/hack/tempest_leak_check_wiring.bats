#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify how TEMPEST_KEYSTONE_LEAK_CHECK reaches hack/tempest/run-tests.sh:
#   - hack/ci-run-tempest.sh stages hack/tempest/keystone-inventory.py next to
#     tempest.conf and hands the Tempest container -e
#     TEMPEST_KEYSTONE_LEAK_CHECK=off when the variable is unset and the
#     caller's value when it is set; the external-network lookup docker run of
#     the neutron legs gets no such variable;
#   - run_tempest of hack/run-tempest.sh stages the helper too and hands the
#     container fail for SERVICE=keystone, off for any other service, and the
#     caller's value when the variable is set;
#   - hack/tempest/run-tests.sh exits 1 on a value other than off or fail
#     before it touches /tmp, on a host without tempest on PATH, and accepts
#     off, fail, an empty value and no value;
#   - the tempest job of ci.yaml sets fail on the legs whose service starts
#     with keystone and off on the others.
#
# hack/ci-run-tempest.sh runs with the stub kubectl, curl and docker of
# tests/unit/hack/ci_run_tempest_public_network.bats first on PATH: kubectl
# answers the admin-secret read and blocks on a sleeping port-forward, curl
# answers every readiness poll, and docker records each argv in its call
# log and answers a network lookup with one network id. run-tempest.sh
# is sourced in a subshell (its BASH_SOURCE guard keeps main() from running)
# with stub curl, docker, timeout and uname commands. run-tests.sh runs with
# PATH set to a directory that holds only a mkdir stub, which records its
# arguments and exits 1: the script stops at its first mkdir, so a value that
# passes the check is the one that reaches mkdir.
#
# Usage: bin/bats tests/unit/hack/tempest_leak_check_wiring.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

CI_SCRIPT="$PROJECT_ROOT/hack/ci-run-tempest.sh"
LOCAL_SCRIPT="$PROJECT_ROOT/hack/run-tempest.sh"
RUNNER="$PROJECT_ROOT/hack/tempest/run-tests.sh"
HELPER="$PROJECT_ROOT/hack/tempest/keystone-inventory.py"
BASE_PATH="$PATH"
BASH_BIN="$(command -v bash)"
# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh
CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

PASSWORD="Tempest-Admin-Pw-1840"
NETWORK_ID="0b6a3c1e-4f2d-4a8b-9c7e-1d2f3a4b5c6d"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
}

# All fakes of a test share one directory, so a test declares the stubs of
# the one script it runs: ci_stubs, local_stubs or runner_stubs.

# --- Stubs of hack/ci-run-tempest.sh ---------------------------------------
ci_stubs() {
  stub_on kubectl '*'
  # Absolute path: a real forward outlives the suite it serves.
  stub_on kubectl 'port-forward *' --exec 'exec /bin/sleep 600'
  stub_on kubectl 'get *' --out-raw "$(printf '%s' "$PASSWORD" | base64)"
  stub_on curl '*'
  stub_script docker <<STUB
case " \$* " in
  *" network list "*) echo "$NETWORK_ID" ;;
esac
exit 0
STUB
}

# --- Stubs of hack/run-tempest.sh ------------------------------------------
# curl succeeds, so run_tempest reuses the forward on localhost:5000 and
# never calls kubectl.
local_stubs() {
  stub_on curl '*'
  stub_on docker '*'
  stub_script timeout <<'STUB'
shift
exec "$@"
STUB
  stub_script uname <<'STUB'
echo Linux
STUB
}

# --- The only command run-tests.sh finds -----------------------------------
runner_stubs() {
  stub_script mkdir <<'STUB'
exit 1
STUB
}

# run_ci_case <name> <value|unset> <with-neutron: yes|no>
# Runs hack/ci-run-tempest.sh as a keystone leg, or as a neutron leg whose
# tempest.conf names ${NEUTRON_PUBLIC_NETWORK_ID}, with
# TEMPEST_KEYSTONE_LEAK_CHECK set to <value> or unset. Sets DIR; output and
# status are those of run.
run_ci_case() {
  local neutron="$3"
  DIR="$TMP_DIR/ci-$1"
  mkdir -p "$DIR/config"
  printf '%s\n' '[identity]' \
    'uri_v3 = http://keystone-tempest-2026-1.openstack.svc:5000/v3' '' \
    '[auth]' "admin_password = \${KEYSTONE_ADMIN_PASSWORD}" \
    >"$DIR/config/tempest.conf"
  if [ "$neutron" = yes ]; then
    printf '%s\n' '' '[network]' \
      "public_network_id = \${NEUTRON_PUBLIC_NETWORK_ID}" \
      >>"$DIR/config/tempest.conf"
  fi
  printf '%s\n' 'tempest.api.identity' 'keystone_tempest_plugin.tests' \
    >"$DIR/config/include-tests.txt"
  stub_calls_clear
  run ci_wrapper "$2" "$neutron"
}

# ci_wrapper <value|unset> <with-neutron: yes|no>
# Runs hack/ci-run-tempest.sh on the case in DIR, for run_ci_case.
ci_wrapper() {
  local value="$1" neutron="$2"
  (
    unset GLANCE_K8S_NAME BARBICAN_K8S_NAME CINDER_K8S_NAME NOVA_K8S_NAME \
      NOVA_CONSOLE_K8S_NAME PLACEMENT_K8S_NAME NEUTRON_K8S_NAME \
      TEMPEST_KEYSTONE_LEAK_CHECK
    if [ "$value" != unset ]; then
      export TEMPEST_KEYSTONE_LEAK_CHECK="$value"
    fi
    if [ "$neutron" = yes ]; then
      export NEUTRON_K8S_NAME=neutron-tempest-2026-1
    fi
    PATH="$STUB_DIR/bin:$BASE_PATH"
    CONFIG_DIR="$DIR/config"
    OUTPUT_DIR="$DIR/output"
    GITHUB_WORKSPACE="$DIR"
    SERVICE_K8S_NAME=keystone-tempest-2026-1
    export PATH CONFIG_DIR OUTPUT_DIR GITHUB_WORKSPACE SERVICE_K8S_NAME
    TEMPEST_IMAGE=ghcr.io/c5c3/tempest:2026.1 bash "$CI_SCRIPT" 2>&1
  )
}

# run_local_case <name> <service> <value|unset>
# Sources hack/run-tempest.sh with SERVICE=<service> and
# TEMPEST_KEYSTONE_LEAK_CHECK set to <value> or unset, then runs run_tempest.
# run does not test local_wrapper by || or if, which would switch off the
# script's set -e inside it. Sets DIR; output and status are those of run.
run_local_case() {
  DIR="$TMP_DIR/local-$1"
  mkdir -p "$DIR"
  stub_calls_clear
  run local_wrapper "$2" "$3"
}

# local_wrapper <service> <value|unset>
# Runs run_tempest of hack/run-tempest.sh on the case in DIR, for
# run_local_case.
local_wrapper() {
  local service="$1" value="$2"
  (
    unset TEMPEST_KEYSTONE_LEAK_CHECK SERVICE_NAME RELEASE
    if [ "$value" != unset ]; then
      TEMPEST_KEYSTONE_LEAK_CHECK="$value"
    fi
    PATH="$STUB_DIR/bin:$BASE_PATH"
    SERVICE="$service"
    OUTPUT_DIR="$DIR/output"
    # shellcheck source=hack/run-tempest.sh
    source "$LOCAL_SCRIPT"
    run_tempest "$PASSWORD" 2>&1
  )
}

# run_runner <env assignment>...
# Runs hack/tempest/run-tests.sh with nothing but the given variables, a
# PATH that holds only the mkdir stub, and TEMPEST_CONCURRENCY=1. Sets MKDIRS
# (the recorded mkdir calls); output and status are those of run.
run_runner() {
  stub_calls_clear
  run runner "$@"
  MKDIRS="$(stub_calls mkdir)"
}

# runner <env assignment>...
# Runs hack/tempest/run-tests.sh in TMP_DIR, for run_runner. env -i keeps the
# two variables that trace it for the executed-script check.
runner() {
  cd "$TMP_DIR" && env -i PATH="$STUB_DIR/bin" BASH_ENV="${BASH_ENV:-}" \
    TEST_SHELL_EXECUTED_LOG="${TEST_SHELL_EXECUTED_LOG:-}" \
    TEMPEST_CONCURRENCY=1 "$@" "$BASH_BIN" "$RUNNER" 2>&1
}

# assert_helper_staged <case> <config dir>
assert_helper_staged() {
  local staged="$2/keystone-inventory.py"
  assert_eq "$1: keystone-inventory.py is staged next to tempest.conf" "yes" \
    "$([ -f "$staged" ] && cmp -s "$staged" "$HELPER" && echo yes || echo no)"
  assert_eq "$1: the staged helper is executable" "yes" \
    "$([ -x "$staged" ] && echo yes || echo no)"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "hack/ci-run-tempest.sh hands the container off when the variable is unset" {
  ci_stubs
  run_ci_case unset unset no

  assert_eq "it exits 0" "0" "$status"
  assert_not_contains "it prints no ::error::" "$output" "::error::"
  assert_contains "the Tempest container gets =off" \
    "$(stub_calls docker | grep -F run-tests.sh)" \
    "-e TEMPEST_KEYSTONE_LEAK_CHECK=off "
  assert_helper_staged "unset" "$DIR/output/config"
}

@test "hack/ci-run-tempest.sh hands the container the caller's fail" {
  ci_stubs
  run_ci_case fail fail no

  assert_eq "it exits 0" "0" "$status"
  assert_contains "the Tempest container gets =fail" \
    "$(stub_calls docker | grep -F run-tests.sh)" \
    "-e TEMPEST_KEYSTONE_LEAK_CHECK=fail "
  assert_helper_staged "fail" "$DIR/output/config"
}

@test "the external-network lookup docker run gets no TEMPEST_KEYSTONE_LEAK_CHECK" {
  ci_stubs
  run_ci_case neutron fail yes

  assert_eq "it exits 0" "0" "$status"
  assert_eq "it makes two docker calls" "2" "$(stub_calls docker | grep -c .)"
  assert_not_contains "the network lookup gets no leak check variable" \
    "$(stub_calls docker | grep -F "network list")" "TEMPEST_KEYSTONE_LEAK_CHECK"
  assert_eq "one docker call carries the variable, the Tempest run" "1" \
    "$(stub_calls docker | grep -c TEMPEST_KEYSTONE_LEAK_CHECK)"
  assert_contains "and that call runs the suites" \
    "$(stub_calls docker | grep -F TEMPEST_KEYSTONE_LEAK_CHECK)" "run-tests.sh"
}

@test "run_tempest of hack/run-tempest.sh defaults by SERVICE and keeps a set value" {
  local_stubs
  local service value want
  while read -r service value want; do
    run_local_case "$service-$value" "$service" "$value"
    soft assert_eq "SERVICE=$service, variable $value: run_tempest exits 0" "0" "$status"
    soft assert_contains "SERVICE=$service, variable $value: the container gets =$want" \
      "$(stub_calls docker | grep -F run-tests.sh)" \
      "-e TEMPEST_KEYSTONE_LEAK_CHECK=$want "
    soft assert_helper_staged "SERVICE=$service, variable $value" \
      "$DIR/output/config"
  done <<'CASES'
keystone unset fail
glance unset off
glance fail fail
keystone off off
CASES
}

@test "hack/tempest/run-tests.sh exits 1 on a value other than off or fail" {
  runner_stubs
  assert_eq "the runner's PATH has no tempest" "no" \
    "$(PATH="$STUB_DIR/bin" command -v tempest >/dev/null && echo yes || echo no)"

  local value
  for value in warn FAIL; do
    run_runner "TEMPEST_KEYSTONE_LEAK_CHECK=$value"
    soft assert_eq "$value: it exits 1" "1" "$status"
    soft assert_eq "$value: it prints the one error line" \
      "ERROR: TEMPEST_KEYSTONE_LEAK_CHECK must be off or fail, got '$value'." \
      "$output"
    soft assert_eq "$value: it creates no /tmp/tempest-workspace" "" "$MKDIRS"
  done

  run_runner TEMPEST_KEYSTONE_LEAK_CHECK=warn TEMPEST_ERROR_PREFIX=::error::
  assert_eq "the error line takes TEMPEST_ERROR_PREFIX" \
    "::error::TEMPEST_KEYSTONE_LEAK_CHECK must be off or fail, got 'warn'." \
    "$output"
}

@test "hack/tempest/run-tests.sh passes off, fail, empty and unset to its first mkdir" {
  runner_stubs
  local setting
  for setting in TEMPEST_KEYSTONE_LEAK_CHECK=off TEMPEST_KEYSTONE_LEAK_CHECK=fail \
    TEMPEST_KEYSTONE_LEAK_CHECK= UNRELATED=1; do
    run_runner "$setting"
    soft assert_not_contains "$setting: the value check passes" "$output" \
      "must be off or fail"
    soft assert_eq "$setting: the script reaches its first mkdir" \
      "-p /tmp/tempest-workspace /tmp/tempest-logs" "$MKDIRS"
  done
}

@test "the Run Tempest API tests step sets the variable from matrix.service" {
  # The literal ${{ }} expression is the expected text.
  # shellcheck disable=SC2016
  assert_contains "fail where matrix.service starts with keystone, off elsewhere" \
    "$(job_step tempest "Run Tempest API tests")" \
    'TEMPEST_KEYSTONE_LEAK_CHECK: ${{ startsWith(matrix.service, '"'keystone'"') && '"'fail'"' || '"'off'"' }}'
}
