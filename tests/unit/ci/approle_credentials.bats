#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/barbican/approle-credentials.sh, which writes the two
# Secrets a brownfield BarbicanSecretStore reads:
#   - it logs in through the port-forward without a token, reads the role ID
#     and mints a secret ID with the client token, writes both Secrets into
#     the target namespace, and leaves no port-forward and nothing under
#     TMPDIR
#   - without an argument it exits 2 and does not fall back to NAMESPACE
#   - a missing CA Secret, an empty ca.crt, each empty answer, a forward that
#     never answers and a refused login exit 1 with a message of their own
#   - APPROLE_LOCAL_PORT moves the local port, and a failed revoke of the
#     client token does not fail the run
#
# kubectl, curl and sleep are fakes, so nothing listens on the local port. The
# fake curl writes the answer of OpenBao to its --output file and prints the
# HTTP code, as the real one does.
#
# The tests need python3.
#
# Usage: bin/bats tests/unit/ci/approle_credentials.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

unset APPROLE_LOCAL_PORT NAMESPACE

SCRIPT="$PROJECT_ROOT/tests/e2e/barbican/approle-credentials.sh"
GET_CA='get secret openbao-instance-tls-ca -n openstack'
READ_CA_OK='OK: read the trust bundle from openstack/openbao-instance-tls-ca'
FORWARD_OK='OK: forwarded openstack/openbao-instance:8200 to 127.0.0.1:18200'
LOGIN_OK='OK: logged in through auth/kubernetes as role provisioner'
WROTE_OK='OK: wrote target-ns/barbican-brownfield-approle and target-ns/openbao-instance-ca'

# The script starts the port-forward in the background. The fake one reports
# its start through a FIFO, and the first health check waits for that, so its
# call is always in the log. Then it runs until it is killed, as the real one
# does. The two waits end after 5 s and 10 s, so a script that does not start
# or kill it fails a test instead of hanging it.
AWAIT_FORWARD='read -r -t 5 _ <>"$STUB_DIR/state/forwarded"'

# An instance that answers every call of the script.
setup() {
  require_tool python3
  SCRIPT_TMPDIR="$BATS_TEST_TMPDIR/tmp"
  mkdir "$SCRIPT_TMPDIR"
  stub_on sleep '*'
  stub_on kubectl "$GET_CA"
  stub_on kubectl "$GET_CA -o jsonpath={.data.ca\\\\.crt}" --out-raw "$(echo 'the CA bundle' | base64)"
  stub_on kubectl 'create token openbao-instance-provisioner -n openstack --audience=openbao-instance' --out jwt-1
  stub_on kubectl 'port-forward *' --exec '
    echo "the log of the port-forward"
    echo "$$" >"$STUB_DIR/state/forward-pid"
    echo started >"$STUB_DIR/state/forwarded"
    read -r -t 10 _ <>"$STUB_DIR/state/never"
    : >"$STUB_DIR/state/forward-not-killed"'
  stub_on kubectl 'create secret generic barbican-brownfield-approle *' --out 'manifest of the credentials'
  stub_on kubectl 'create secret generic openbao-instance-ca *' --exec \
    'for arg; do [ "${arg#--from-file=ca.crt=}" = "$arg" ] || cat "${arg#--from-file=ca.crt=}"; done'
  stub_on kubectl 'apply -f -' --exec 'cat >>"$STUB_DIR/state/applied"; echo "secret applied"'
  mkfifo "$STUB_DIR/state/forwarded" "$STUB_DIR/state/never"
  stub_on curl '*/v1/sys/health'
  stub_on curl '*/v1/sys/health' --exec "$AWAIT_FORWARD" --times 1
  bao_answers auth/kubernetes/login 200 '{"auth":{"client_token":"client-1"}}'
  bao_answers auth/approle/role/barbican/role-id 200 '{"data":{"role_id":"role-1"}}'
  bao_answers auth/approle/role/barbican/secret-id 200 '{"data":{"secret_id":"secret-1"}}'
  bao_answers auth/token/revoke-self 204 ''
}

# bao_answers <path> <HTTP code> <body>
bao_answers() {
  stub_on curl "*/v1/$1" --exec "
    while [ \"\$1\" != --output ]; do shift; done
    printf %s '$3' >\"\$2\"
    printf %s $2"
}

# run_script [<argument>...]
run_script() {
  run --separate-stderr with_stubs env TMPDIR="$SCRIPT_TMPDIR" bash "$SCRIPT" "$@"
}

# calls <command>: its calls, with WORK for the directory the script creates
# under TMPDIR.
calls() {
  stub_calls "$1" | sed "s|$SCRIPT_TMPDIR/[^/ ]*/|WORK/|g"
}

# assert_refused <message> [<line of stdout>...]: the script exits 1 with the
# message after those lines. It writes no Secret and cleans up.
assert_refused() {
  local message="$1"
  shift
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the reason" "ERROR: $message" "$stderr"
  assert_eq "it got as far as expected" "$(printf '%s\n' "$@")" "$output"
  assert_eq "it writes no Secret" "" "$(stub_calls_matching '^kubectl (create secret|apply) ')"
  assert_eq "it leaves nothing under TMPDIR" "" "$(ls -A "$SCRIPT_TMPDIR")"
}

@test "it writes both Secrets, logs in without a token and leaves TMPDIR empty" {
  local api=https://openbao-instance.openstack.svc:18200/v1
  local tls='--cacert WORK/ca.crt --resolve openbao-instance.openstack.svc:18200:127.0.0.1'
  local args="--silent --show-error $tls --max-time 30 --request" forward_pid
  run_script target-ns
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it reports each step" "$READ_CA_OK
$FORWARD_OK
$LOGIN_OK
OK: read the barbican AppRole role ID and minted a secret ID
secret applied
secret applied
$WROTE_OK" "$output"
  assert_eq "it renders both Secrets for the target namespace" \
    'create secret generic barbican-brownfield-approle --namespace target-ns --from-literal=role-id=role-1 --from-literal=secret-id=secret-1 --dry-run=client -o yaml
create secret generic openbao-instance-ca --namespace target-ns --from-file=ca.crt=WORK/ca.crt --dry-run=client -o yaml' \
    "$(calls kubectl | grep '^create secret ')"
  assert_eq "it applies both, the second with the decoded bundle" 'manifest of the credentials
the CA bundle' "$(cat "$STUB_DIR/state/applied")"
  assert_eq "it forwards the local port to the instance" \
    'port-forward -n openstack svc/openbao-instance 18200:8200' "$(calls kubectl | grep '^port-forward ')"
  assert_eq "only the calls after the login carry the client token" \
    "--silent $tls --max-time 5 --output /dev/null $api/sys/health
$args POST --output WORK/login.json --write-out %{http_code} --data {\"role\":\"provisioner\",\"jwt\":\"jwt-1\"} $api/auth/kubernetes/login
$args GET --output WORK/role-id.json --write-out %{http_code} --header X-Vault-Token: client-1 $api/auth/approle/role/barbican/role-id
$args POST --output WORK/secret-id.json --write-out %{http_code} --header X-Vault-Token: client-1 $api/auth/approle/role/barbican/secret-id
$args POST --output WORK/revoke.json --write-out %{http_code} --header X-Vault-Token: client-1 $api/auth/token/revoke-self" \
    "$(calls curl)"
  assert_eq "it leaves nothing under TMPDIR" "" "$(ls -A "$SCRIPT_TMPDIR")"
  assert_file_not_exists "$STUB_DIR/state/forward-not-killed"
  forward_pid="$(cat "$STUB_DIR/state/forward-pid")"
  run kill -0 "$forward_pid"
  assert_nonzero_exit "the port-forward has ended" "$status"
}

# Chainsaw sets NAMESPACE for every script of a suite.
@test "no argument exits 2, also with NAMESPACE set" {
  export NAMESPACE=chainsaw-ns
  run_script
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "the usage goes to stderr" "usage: approle-credentials.sh <target-namespace>" "$stderr"
  assert_eq "nothing goes to stdout" "" "$output"
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "a missing CA Secret exits 1" {
  stub_on kubectl "$GET_CA" --rc 1 --err 'Error from server (NotFound)'
  run_script target-ns
  assert_refused "Secret openstack/openbao-instance-tls-ca not found; the proving OpenBao instance is not deployed"
  assert_eq "it makes no other call" "kubectl $GET_CA" "$(stub_calls)"
}

@test "an empty ca.crt exits 1" {
  stub_on kubectl "$GET_CA -o *" --out-raw ''
  run_script target-ns
  assert_refused "Secret openstack/openbao-instance-tls-ca carries no ca.crt data"
  assert_eq "it makes no call after the two reads" "kubectl $GET_CA
kubectl $GET_CA -o jsonpath={.data.ca\\.crt}" "$(stub_calls)"
}

# check_empty_answer <message> <lines of stdout> <command>...: run the script
# after the command declared the empty answer.
check_empty_answer() {
  local message="$1" lines_before="$2"
  shift 2
  "$@"
  run_script target-ns
  assert_refused "$message" "$lines_before"
}
bats_test_function --description "an empty ServiceAccount token exits 1" -- \
  check_empty_answer \
  "minting a token for ServiceAccount openstack/openbao-instance-provisioner returned nothing" \
  "$READ_CA_OK" stub_on kubectl 'create token *'
bats_test_function --description "a login without a client token exits 1" -- \
  check_empty_answer "the Kubernetes-auth login returned no client token" \
  "$READ_CA_OK"$'\n'"$FORWARD_OK" bao_answers auth/kubernetes/login 200 '{"auth":null}'
bats_test_function --description "an empty role-id exits 1" -- \
  check_empty_answer "auth/approle/role/barbican/role-id returned an empty role-id" \
  "$READ_CA_OK"$'\n'"$FORWARD_OK"$'\n'"$LOGIN_OK" \
  bao_answers auth/approle/role/barbican/role-id 200 '{"data":{"role_id":""}}'
bats_test_function --description "an empty secret-id exits 1" -- \
  check_empty_answer "auth/approle/role/barbican/secret-id returned an empty secret-id" \
  "$READ_CA_OK"$'\n'"$FORWARD_OK"$'\n'"$LOGIN_OK" \
  bao_answers auth/approle/role/barbican/secret-id 200 '{"data":{}}'

@test "a forward that never answers exits 1 after 30 waits" {
  stub_on curl '*/v1/sys/health' --rc 7
  stub_on curl '*/v1/sys/health' --exec "$AWAIT_FORWARD; exit 7" --times 1
  run_script target-ns
  assert_refused "https://openbao-instance.openstack.svc:18200 did not answer through the port-forward
the log of the port-forward" "$READ_CA_OK"
  assert_eq "it waits 1 s 30 times" "30 1" "$(stub_calls sleep | uniq -c | awk '{ print $1, $2 }')"
  assert_eq "it asks 30 times and does not log in" 30 "$(stub_calls curl | grep -c .)"
}

@test "a refused login exits 1 with the status and the body" {
  bao_answers auth/kubernetes/login 403 '{"errors":["permission denied"]}'
  run_script target-ns
  assert_refused 'the Kubernetes-auth login as role provisioner failed with HTTP 403
{"errors":["permission denied"]}' "$READ_CA_OK" "$FORWARD_OK"
  assert_eq "it makes no call after the login" 2 "$(stub_calls curl | grep -c .)"
}

@test "APPROLE_LOCAL_PORT moves the local port" {
  export APPROLE_LOCAL_PORT=18299
  run_script target-ns
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "it reports the port" "$output" \
    'OK: forwarded openstack/openbao-instance:8200 to 127.0.0.1:18299'
  assert_eq "the port-forward listens on it" \
    'port-forward -n openstack svc/openbao-instance 18299:8200' "$(calls kubectl | grep '^port-forward ')"
  assert_eq "all five requests go to it" 5 "$(calls curl |
    grep -c -- '--resolve openbao-instance.openstack.svc:18299:127.0.0.1 .* https://openbao-instance.openstack.svc:18299/v1/')"
}

@test "a failed revoke does not fail the run" {
  stub_on curl '*/v1/auth/token/revoke-self' --rc 56 --err 'curl: the connection is gone'
  run_script target-ns
  assert_eq "the revoke failed" 'curl: the connection is gone' "$stderr"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "its last line reports the Secrets" "$WROTE_OK" "$(sed -n '$p' <<<"$output")"
  assert_eq "it leaves nothing under TMPDIR" "" "$(ls -A "$SCRIPT_TMPDIR")"
}
