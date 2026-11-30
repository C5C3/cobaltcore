#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-autoscaling/mariadb-sql.sh, which runs one SQL statement as
# root in the MariaDB pod:
#   - the statement reaches the mariadb client as one argument, the client
#     reads the root password as MYSQL_PWD, and the password travels over
#     stdin, so no command line holds it
#   - the password is read from the Secret key the CR names, or from
#     "password" when the CR names none
#   - any number of arguments but one exits 2 and calls nothing
#   - a CR without a root Secret reference and an empty password exit 1
#   - a failed read of the CR, be it the Secret's name or the key, and a
#     failed exec end the script with their exit status
#
# kubectl is a fake. Its exec saves stdin and then runs the pod's command here
# with sh and a fake mariadb client, so the shell code the script sends to the
# pod is executed too. No server is involved.
#
# Usage: bin/bats tests/unit/ci/autoscaling_mariadb_sql.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e-autoscaling/mariadb-sql.sh"
STATEMENT="SELECT User FROM mysql.user WHERE User='glance'"
PASSWORD='r00t pass$word'
GET_MARIADB='get mariadb openstack-db -n openstack -o jsonpath={.spec.rootPasswordSecretKeyRef'
NAME_CALL="$GET_MARIADB.name}"
KEY_CALL="$GET_MARIADB.key}"

# The CR names the key root-pw of the Secret db-root, and the client prints
# one row.
setup() {
  local encoded
  encoded="$(printf '%s' "$PASSWORD" | base64)"
  stub_on kubectl "$NAME_CALL" --out-raw db-root
  stub_on kubectl "$KEY_CALL" --out-raw root-pw
  stub_on kubectl 'get secret db-root -n openstack -o jsonpath={.data.root-pw}' --out-raw "$encoded"
  stub_on kubectl 'get secret db-root -n openstack -o jsonpath={.data.password}' --out-raw "$encoded"
  stub_on kubectl 'exec -i -n openstack openstack-db-0 -c mariadb -- sh -c *' --exec '
    cat >"$STUB_DIR/state/stdin"
    while [ "$1" != -- ]; do shift; done
    shift
    "$@" <"$STUB_DIR/state/stdin"'
  stub_on mariadb "-uroot -N -e $STATEMENT" --exec '
    [ "$#" -eq 4 ] || exit 98
    printf "%s" "$MYSQL_PWD" >"$STUB_DIR/state/client-password"
    echo glance'
}

run_script() {
  run --separate-stderr with_stubs bash "$SCRIPT" "$@"
}

# secret_reads: the keys the script read from the Secret db-root.
secret_reads() {
  stub_calls kubectl | sed -n 's/^get secret db-root -n openstack -o jsonpath=//p'
}

@test "the statement runs as root, with the password on stdin and in no call" {
  run_script "$STATEMENT"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it prints the client's rows" glance "$output"
  assert_eq "the client runs the statement as root, without column names" \
    "-uroot -N -e $STATEMENT" "$(stub_calls mariadb)"
  assert_eq "it reads the key the CR names" '{.data.root-pw}' "$(secret_reads)"
  assert_eq "the password goes to the pod over stdin" "$PASSWORD" "$(cat "$STUB_DIR/state/stdin")"
  assert_eq "the client reads it as MYSQL_PWD" "$PASSWORD" "$(cat "$STUB_DIR/state/client-password")"
  assert_eq "the log holds the four calls to kubectl and the one to the client" 5 \
    "$(stub_calls | grep -cE '^(kubectl|mariadb) ')"
  assert_not_contains "none of them holds the password" "$(stub_calls)" "$PASSWORD"
}

@test "a reference without a key reads data.password" {
  stub_on kubectl "$KEY_CALL" --out-raw ''
  run_script "$STATEMENT"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it prints the client's rows" glance "$output"
  assert_eq "it reads the key password" '{.data.password}' "$(secret_reads)"
  assert_eq "that password goes to the pod over stdin" "$PASSWORD" "$(cat "$STUB_DIR/state/stdin")"
}

check_usage() {
  run_script "$@"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "the usage goes to stderr" "usage: $SCRIPT <statement>" "$stderr"
  assert_eq "nothing goes to stdout" "" "$output"
  assert_eq "nothing is called" "" "$(stub_calls)"
}
bats_test_function --description "no argument exits 2 without a call" -- check_usage
bats_test_function --description "two arguments exit 2 without a call" -- check_usage 'SELECT 1' 'SELECT 2'

@test "a CR without a root Secret reference exits 1" {
  stub_on kubectl "$NAME_CALL" --out-raw ''
  run_script "$STATEMENT"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it says what the CR lacks" \
    "ERROR: MariaDB openstack-db names no spec.rootPasswordSecretKeyRef" "$stderr"
  assert_eq "it only reads the CR" "$NAME_CALL
$KEY_CALL" "$(stub_calls kubectl)"
}

# check_empty_password <key of the reference> <key the script reads>
check_empty_password() {
  stub_on kubectl "$KEY_CALL" --out-raw "$1"
  stub_on kubectl 'get secret *' --out-raw ''
  run_script "$STATEMENT"
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the Secret and the key" "ERROR: the MariaDB root Secret db-root carries no $2" "$stderr"
  assert_eq "it read that key" "{.data.$2}" "$(secret_reads)"
  assert_eq "it runs nothing in the pod" "" "$(stub_calls_matching '^kubectl exec ')"
}
bats_test_function --description "an empty password exits 1" -- check_empty_password root-pw root-pw
bats_test_function --description "an empty password exits 1 when the reference names no key" -- \
  check_empty_password '' password

# check_failed_get <failed call> <all calls>
check_failed_get() {
  stub_on kubectl "$1" --rc 3 --err 'Error from server: no mariadb'
  run_script "$STATEMENT"
  assert_eq "the script exits with the status of kubectl" 3 "$status"
  assert_eq "kubectl's message reaches stderr" 'Error from server: no mariadb' "$stderr"
  assert_eq "nothing follows the failed call" "$2" "$(stub_calls kubectl)"
}
bats_test_function --description "a failed get mariadb for the Secret's name ends the script with its status" -- \
  check_failed_get "$NAME_CALL" "$NAME_CALL"
bats_test_function --description "a failed get mariadb for the key ends the script with its status" -- \
  check_failed_get "$KEY_CALL" "$NAME_CALL"$'\n'"$KEY_CALL"

@test "a failed exec ends the script with its status" {
  stub_on kubectl 'exec *' --rc 4 --err 'ERROR 1045 (28000): Access denied'
  run_script "$STATEMENT"
  assert_eq "the script exits with the status of kubectl" 4 "$status"
  assert_eq "kubectl's message reaches stderr" 'ERROR 1045 (28000): Access denied' "$stderr"
  assert_eq "nothing goes to stdout" "" "$output"
}
