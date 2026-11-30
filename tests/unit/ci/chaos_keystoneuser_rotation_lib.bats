#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the helpers of the KeystoneUser rotation outage suite
# (tests/e2e-chaos/keystoneuser-rotation-keystone-outage/probe-lib.sh)
# against a stub kubectl:
#   - the prefix of the order's children, one condition of the order, the
#     copy of the delivered Secret and the hash of a Secret
#   - the probe Job that logs in with a delivered Secret: what it applies,
#     each outcome it judges, and the moment it gives up
#
# The code runs in the directory of the suite, where the template of the
# probe Job is. An apply keeps its stdin. The sleep stub returns at once, and
# each read of the clock moves it on by 300 seconds, past the limit of 240, so
# a Job without an outcome ends the wait at its first read. Two tests take
# steps of 239 and 240 seconds for the limit itself. The helpers that read the
# password reference and keep the state of the suite are left out. Needs jq.
#
# Usage: bin/bats tests/unit/ci/chaos_keystoneuser_rotation_lib.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e-chaos/keystoneuser-rotation-keystone-outage"
LIB="$SUITE/probe-lib.sh"

setup() {
  require_tool jq
  stub_on sleep '*'
  stub_clock 300
  stub_on kubectl 'delete job *'
  stub_on kubectl 'apply *-f -' --exec 'cat >"$STUB_DIR/state/applied"'
}

# run_lib <shell code>
# Runs the code in the directory of the suite, with the library sourced under
# set -euo pipefail.
run_lib() {
  run --separate-stderr with_stubs env NAMESPACE=openstack \
    bash -c "set -euo pipefail; cd '$SUITE'; . '$LIB'; $1"
}

# answer_job <job> <condition types> <log>
# The types of the Job's true conditions, and the log of its pod.
answer_job() {
  stub_on kubectl "get job $1 -n openstack-tenant *" --out-raw "$2"
  stub_on kubectl "logs -n openstack-tenant job/$1" --out "$3"
}

# --- (a) prefix ---
@test "prefix strips the suffix user off the name of the K-ORC User" {
  stub_on kubectl 'get users.openstack.k-orc.cloud *' --out-raw cp-ku-rot-user
  run_lib prefix
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints the prefix" cp-ku-rot- "$output"
  assert_eq "it selects the User by the labels of the order" \
    'get users.openstack.k-orc.cloud -n openstack -l c5c3.io/keystoneuser-name=ku-rot,c5c3.io/keystoneuser-namespace=openstack-tenant -o jsonpath={.items[0].metadata.name}' \
    "$(stub_calls kubectl)"
}

@test "prefix returns 1 on an empty answer" {
  stub_on kubectl 'get users.openstack.k-orc.cloud *'
  run_lib prefix
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the namespace on stderr" "FAIL: no K-ORC User of the order in openstack" "$stderr"
  assert_eq "it prints no prefix" "" "$output"
}

# --- (b) ku_condition ---
@test "ku_condition asks for status and reason of one condition type" {
  stub_on kubectl 'get keystoneuser *' --out-raw False/KeystoneUnreachable
  run_lib 'ku_condition UserReady'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints both" False/KeystoneUnreachable "$output"
  assert_eq "it filters both by the type" \
    "get keystoneuser ku-rot -n openstack-tenant -o jsonpath={.status.conditions[?(@.type=='UserReady')].status}/{.status.conditions[?(@.type=='UserReady')].reason}" \
    "$(stub_calls kubectl)"
}

# --- (c) the Secrets ---
@test "copy_gen1 applies the type and the data of the delivered Secret alone" {
  stub_on kubectl 'get secret ku-rot-credentials -n openstack-tenant -o json' --out '{
    "apiVersion": "v1", "kind": "Secret", "type": "Opaque",
    "metadata": {
      "name": "ku-rot-credentials", "namespace": "openstack-tenant", "uid": "0d9c-uid",
      "labels": {"c5c3.io/keystoneuser-name": "ku-rot"},
      "ownerReferences": [{"kind": "KeystoneUser", "name": "ku-rot"}]
    },
    "data": {"password": "czNjcjN0"}}'
  run_lib copy_gen1
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it applies the copy without labels and owner" \
    '{"apiVersion":"v1","data":{"password":"czNjcjN0"},"kind":"Secret","metadata":{"name":"ku-rot-gen1-credentials","namespace":"openstack-tenant"},"type":"Opaque"}' \
    "$(jq -cS . "$STUB_DIR/state/applied")"
  # Both calls run at once, as two ends of a pipe, so their order varies.
  assert_eq "it applies on the server, and no argument holds the password" \
    "apply --server-side -f -
get secret ku-rot-credentials -n openstack-tenant -o json" "$(stub_calls kubectl | LC_ALL=C sort)"
}

@test "secret_hash returns 1 on a Secret without data" {
  stub_on kubectl 'get secret ku-rot-credentials -n openstack-tenant -o json' --out '{}'
  run_lib 'secret_hash ku-rot-credentials'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the Secret and its namespace on stderr" \
    "FAIL: Secret ku-rot-credentials in openstack-tenant holds no data" "$stderr"
  assert_eq "it prints no hash" "" "$output"
}

# --- (d) a Job that should complete ---
@test "run_auth_job passes a completed Job with its OK line" {
  answer_job ku-rot-auth-new 'SuccessCriteriaMet Complete' \
    "| id | gAAAAB-token |
OK: the credentials authenticate"
  run_lib 'run_auth_job ku-rot-auth-new ku-rot-credentials complete'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it reports the Secret and prints no log, which holds the token" \
    "OK: Job ku-rot-auth-new authenticated with ku-rot-credentials" "$output"
  assert_eq "it removes the old Job, applies the new one and reads its outcome and its log" \
    'delete job ku-rot-auth-new -n openstack-tenant --ignore-not-found --wait=true
apply -f -
get job ku-rot-auth-new -n openstack-tenant -o jsonpath={.status.conditions[?(@.status=="True")].type}
logs -n openstack-tenant job/ku-rot-auth-new' "$(stub_calls kubectl)"
  assert_file_contains_fixed "the template gets the name of the Job" \
    "$STUB_DIR/state/applied" '  name: "ku-rot-auth-new"'
  assert_file_contains_fixed "the template gets the namespace of the suite" \
    "$STUB_DIR/state/applied" '  namespace: "openstack-tenant"'
  assert_file_contains_fixed "the template gets the Secret" \
    "$STUB_DIR/state/applied" '          secretName: "ku-rot-credentials"'
  assert_file_not_matches "no placeholder is left" "$STUB_DIR/state/applied" '@[A-Z]*@'
}

@test "run_auth_job returns 1 on a completed Job without its OK line" {
  answer_job ku-rot-auth-new 'SuccessCriteriaMet Complete' '| id | gAAAAB-token |'
  run_lib 'run_auth_job ku-rot-auth-new ku-rot-credentials complete'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the Job and prints no log" \
    "FAIL: Job ku-rot-auth-new completed without its OK line" "$output"
}

# --- (e) a Job that should fail, and a wrong end state ---
@test "run_auth_job passes a failed Job with HTTP 401 in its log" {
  answer_job ku-rot-auth-old 'FailureTarget Failed' 'The request requires authentication. (HTTP 401)'
  run_lib 'run_auth_job ku-rot-auth-old ku-rot-gen1-credentials failed'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it reports the refusal" "OK: Job ku-rot-auth-old was refused with HTTP 401" "$output"
}

@test "run_auth_job returns 1 on a failed Job without HTTP 401 and prints its log" {
  answer_job ku-rot-auth-old 'FailureTarget Failed' 'Service Unavailable (HTTP 503)'
  run_lib 'run_auth_job ku-rot-auth-old ku-rot-gen1-credentials failed'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the Job, then prints the log" \
    "FAIL: Job ku-rot-auth-old failed without HTTP 401 in its log
Service Unavailable (HTTP 503)" "$output"
}

@test "run_auth_job returns 1 on the wrong end state and prints the log without the token" {
  answer_job ku-rot-auth-old 'SuccessCriteriaMet Complete' \
    "| expires | 2026-10-16T05:00:00+0000 |
| id | gAAAAB-token |
OK: the credentials authenticate"
  run_lib 'run_auth_job ku-rot-auth-old ku-rot-gen1-credentials failed'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the state and the wanted one, then prints the rest of the log" \
    "FAIL: Job ku-rot-auth-old ended SuccessCriteriaMet Complete, want failed
| expires | 2026-10-16T05:00:00+0000 |
OK: the credentials authenticate" "$output"
}

@test "run_auth_job returns 1 on a Job that failed and should have completed" {
  answer_job ku-rot-auth-new 'FailureTarget Failed' 'The request requires authentication. (HTTP 401)'
  run_lib 'run_auth_job ku-rot-auth-new ku-rot-credentials complete'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the state and the wanted one, then prints the log" \
    "FAIL: Job ku-rot-auth-new ended FailureTarget Failed, want complete
The request requires authentication. (HTTP 401)" "$output"
}

# --- (f) a Job without an outcome ---
@test "run_auth_job gives up after 240 seconds and lists the pods" {
  answer_job ku-rot-auth-new '' ''
  stub_on kubectl 'get pods -n openstack-tenant -l job-name=ku-rot-auth-new -o wide' \
    --out 'ku-rot-auth-new-x7k2p   0/1   ImagePullBackOff'
  run_lib 'run_auth_job ku-rot-auth-new ku-rot-credentials complete'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the Job, then lists its pods" \
    "FAIL: Job ku-rot-auth-new neither completed nor failed within 240s
ku-rot-auth-new-x7k2p   0/1   ImagePullBackOff" "$output"
}

# check_limit <seconds from the start to the first check of the limit> <sleep calls>
# A Job that cannot be read has no outcome yet.
check_limit() {
  stub_clock "$1"
  stub_on kubectl 'get job *' --rc 1 --err 'the stub refuses the read'
  stub_on kubectl 'get pods *'
  run_lib 'run_auth_job ku-rot-auth-new ku-rot-credentials complete'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the limit" \
    "FAIL: Job ku-rot-auth-new neither completed nor failed within 240s" "$output"
  assert_eq "it waits for another read only before the limit" "$2" "$(stub_calls sleep)"
}
bats_test_function --description "run_auth_job reads the Job again after 239 seconds" -- check_limit 239 3
bats_test_function --description "run_auth_job does not read the Job again after 240 seconds" -- check_limit 240 ''
