#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/keystone/fernet-rotation/key-helpers.sh, which steps 7 and 8
# of the fernet-rotation suite source:
#   - sourcing it reads the admin password and the API pod, and an empty
#     password exits 1 before the pod is read
#   - prod_keys prints the key indices in numeric order
#   - wait_projection reads the pod's keys every 2 s until they are the ones
#     it waits for, also after a failed read, and returns 1 at its limit
#   - issue_token sends the password, and validate the token, over stdin
#     without a newline and in no argument
#   - with them, the pod's programs ask Keystone for a token and print it, or
#     validate the token and print the HTTP code, that of an error included
#
# Each test sources the file under set -euo pipefail, as the suite does, with
# a fake kubectl that answers the two reads made at source time. For
# issue_token and validate it runs the Python code for the pod here, with a
# urllib that answers for Keystone. The code of pod_keys is not run.
#
# The tests need jq and python3.
#
# Usage: bin/bats tests/unit/ci/keystone_fernet_key_helpers.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

HELPERS="$PROJECT_ROOT/tests/e2e/keystone/fernet-rotation/key-helpers.sh"
PASSWORD='adm1n pass$word'
TOKEN=gAAAAABfernet-token
GET_PASSWORD='get secret keystone-admin -n openstack -o jsonpath={.data.password}'
GET_POD='get pods -n openstack -l app.kubernetes.io/name=keystone,app.kubernetes.io/instance=keystone-fernet,pod-template-hash -o jsonpath={.items[0].metadata.name}'
READ_POD_KEYS='exec -n openstack keystone-fernet-0 -- python3 -c import os; *"/etc/keystone/fernet-keys"*'

setup() {
  require_tool jq python3
  stub_on kubectl "$GET_PASSWORD" --out-raw "$(printf '%s' "$PASSWORD" | base64)"
  stub_on kubectl 'get pods -n openstack -l *' --out-raw keystone-fernet-0
  stub_on sleep '*'
}

# run_helpers <shell code>: run the code with the helpers sourced.
run_helpers() {
  run --separate-stderr with_stubs bash -c "set -euo pipefail; . '$HELPERS'; $1"
}

# keystone_answers <code>: what Keystone answers to the program in the API
# pod, the token included. kubectl keeps its stdin and runs the program here,
# and its urllib keeps the URL, the headers and the body of the request.
keystone_answers() {
  export KEYSTONE_CODE="$1" KEYSTONE_TOKEN="$TOKEN"
  stub_on kubectl 'exec -i -n openstack keystone-fernet-0 -- python3 -c *' --exec '
    cat >"$STUB_DIR/state/stdin"
    while [ "$1" != -- ]; do shift; done
    shift
    PYTHONPATH="$STUB_DIR/state" "$@" <"$STUB_DIR/state/stdin"'
  mkdir "$STUB_DIR/state/urllib"
  : >"$STUB_DIR/state/urllib/__init__.py"
  cat >"$STUB_DIR/state/urllib/error.py" <<'PY'
class HTTPError(Exception):
    def __init__(self, code):
        self.code = code
PY
  cat >"$STUB_DIR/state/urllib/request.py" <<'PY'
import json
import os

from urllib.error import HTTPError


class Request:
    def __init__(self, url, data=None, headers={}):
        self.sent = [url, headers, json.loads(data or "null")]


class Answer:
    status = int(os.environ["KEYSTONE_CODE"])
    headers = {"X-Subject-Token": os.environ["KEYSTONE_TOKEN"]}

    def __enter__(self):
        return self

    def __exit__(self, *args):
        pass


def urlopen(request):
    with open(os.environ["STUB_DIR"] + "/state/request", "w") as file:
        json.dump(request.sent, file)
    if Answer.status >= 400:
        raise HTTPError(Answer.status)
    return Answer()
PY
}

# assert_over_stdin <what> <value>: the pod read the value over stdin, and no
# call holds it. The dots keep a trailing newline in the comparison, which
# would become part of the password or the token.
assert_over_stdin() {
  assert_eq "the $1 goes to the pod over stdin, without a newline" "$2." \
    "$(cat "$STUB_DIR/state/stdin" && echo .)"
  assert_contains "the log holds the program the pod runs" "$(stub_calls)" 'sys.stdin.read()'
  assert_not_contains "no call holds the $1" "$(stub_calls)" "$2"
}

@test "sourcing the helpers sets ADMIN_PASS and POD" {
  run_helpers 'printf "%s\n" "$ADMIN_PASS" "$POD"'
  assert_eq "sourcing succeeds" 0 "$status"
  assert_eq "ADMIN_PASS is the decoded password, POD the name of the pod" "$PASSWORD
keystone-fernet-0" "$output"
  assert_eq "it makes the two reads" "$GET_PASSWORD
$GET_POD" "$(stub_calls kubectl)"
}

@test "an empty password exits 1 before the pod is read" {
  stub_on kubectl "$GET_PASSWORD" --out-raw ''
  run_helpers 'echo sourced'
  assert_eq "sourcing exits 1" 1 "$status"
  assert_eq "it says why and goes no further" \
    "FAIL: keystone-admin Secret has empty or missing password field" "$output"
  assert_eq "it reads the password alone" "$GET_PASSWORD" "$(stub_calls kubectl)"
}

@test "prod_keys sorts the key indices by number" {
  stub_on kubectl 'get secret keystone-fernet-fernet-keys -n openstack -o json' \
    --out '{"data":{"10":"YQ==","9":"Yg==","0":"Yw=="}}'
  run_helpers prod_keys
  assert_eq "prod_keys returns 0" 0 "$status"
  assert_eq "index 10 comes after index 9" "0 9 10" "$output"
}

@test "wait_projection polls until the pod projects the keys" {
  stub_on kubectl "$READ_POD_KEYS" --out '0 1 2'
  stub_on kubectl "$READ_POD_KEYS" --out '0 1' --times 1
  stub_on kubectl "$READ_POD_KEYS" --rc 1 --err 'error: the container is not ready' --times 1
  run_helpers 'wait_projection "0 1 2" 150; echo projected'
  assert_eq "wait_projection returns 0" 0 "$status"
  assert_eq "it prints nothing" projected "$output"
  assert_eq "the failed read and the old keys count as not yet" 3 \
    "$(stub_calls_matching '^kubectl exec ' | grep -c .)"
  assert_eq "it waits 2 s after each of the two" $'2\n2' "$(stub_calls sleep)"
}

@test "wait_projection gives up at limit 0" {
  stub_on kubectl "$READ_POD_KEYS" --out '0 1'
  run_helpers 'wait_projection "0 1 2" 0; echo projected'
  assert_eq "wait_projection returns 1" 1 "$status"
  assert_eq "it names the pod and both sets of keys" \
    "FAIL: pod keystone-fernet-0 projects keys [0 1], Secret holds [0 1 2] after 0s" "$output"
  assert_eq "it reads the keys once" 1 "$(stub_calls_matching '^kubectl exec ' | grep -c .)"
  assert_eq "it does not wait" "" "$(stub_calls sleep)"
}

@test "issue_token sends the password over stdin" {
  keystone_answers 201
  run_helpers issue_token
  assert_eq "issue_token returns 0" 0 "$status"
  assert_eq "it prints the token" "$TOKEN" "$output"
  assert_over_stdin password "$PASSWORD"
  assert_eq "the program asks for a token of admin with the password" \
    "http://localhost:5000/v3/auth/tokens admin $PASSWORD" \
    "$(jq -r '[.[0], (.[2].auth.identity.password.user | .name, .password)] | join(" ")' "$STUB_DIR/state/request")"
}

# check_validate <HTTP code>
check_validate() {
  keystone_answers "$1"
  run_helpers "validate '$TOKEN'"
  assert_eq "validate returns 0" 0 "$status"
  assert_eq "it prints the HTTP code" "$1" "$output"
  assert_over_stdin token "$TOKEN"
  assert_eq "the program sends the token as both headers and no body" \
    "[\"http://localhost:5000/v3/auth/tokens\",{\"X-Auth-Token\":\"$TOKEN\",\"X-Subject-Token\":\"$TOKEN\"},null]" \
    "$(jq -cS . "$STUB_DIR/state/request")"
}
bats_test_function --description "validate sends the token over stdin and prints the code" -- check_validate 200
bats_test_function --description "validate prints the code of an HTTP error" -- check_validate 404
