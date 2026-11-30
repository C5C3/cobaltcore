#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/c5c3/full-controlplane-keystone/secret-store-checks.sh, the
# checks the full-chain suite makes on the Barbican secret store:
#   - cp_sql sends the MariaDB root password over stdin and puts it on no
#     command line, and returns 1 without a keyRef and without the password
#   - assert_vault_index_rows_added passes when rows were added, and fails
#     when none was or when a count is no number
#   - assert_secret_store_sizing passes, and fails without a limit, without a
#     pod, on a container with another limit, and on an OOMKilled container
#
# Each test sources the file the way the step 1 script of chainsaw-test.yaml
# does it, after CP_NS and BARBICAN_BAO are set, and calls one function with
# a kubectl fake that answers for a healthy store. The fake of kubectl exec
# saves its stdin and prints a row count. The SQL runs nowhere.
#
# Usage: bin/bats tests/unit/ci/c5c3_secret_store_checks.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LIB="$PROJECT_ROOT/tests/e2e/c5c3/full-controlplane-keystone/secret-store-checks.sh"
BAO=controlplane-keystone-barbican-bao
PODS="get pods -n openstack -l app.kubernetes.io/name=openbao,openbao.org/cluster=$BAO"
# The patterns of the two reads that print a line per container. A backslash
# keeps the bracket, star or backslash after it as it is.
LIMITS="$PODS -o "'jsonpath={range .items\[\*\]}{range .spec.containers\[\*\]}{.name}={.resources.limits.memory}{"\\n"}{end}{end}'
REASON='{.name} {.state.terminated.reason} {.lastState.terminated.reason}{"\\n"}{end}'
REASONS="$PODS -o jsonpath={range .items\[\*\]}{range .status.initContainerStatuses\[\*\]}$REASON{range .status.containerStatuses\[\*\]}$REASON{end}"
PASSWORD=s3cr3t
# The lines the sizing check prints before its last one.
STORED="OK: dedicated OpenBaoCluster stores spec.resources.limits.memory 64Mi"
LIMITED="OK: every container of the dedicated OpenBaoCluster $BAO runs under the 64Mi memory limit"

setup() {
  stub_on kubectl 'get mariadb openstack-db -n openstack -o jsonpath={.spec.rootPasswordSecretKeyRef.name}' \
    --out-raw mariadb-root
  stub_on kubectl 'get mariadb openstack-db -n openstack -o jsonpath={.spec.rootPasswordSecretKeyRef.key}' \
    --out-raw root-password
  stub_on kubectl 'get secret mariadb-root -n openstack -o jsonpath={.data.root-password}' \
    --out-raw "$(printf '%s' "$PASSWORD" | base64)"
  rows_after 5
  stub_on kubectl "get openbaoclusters.openbao.org $BAO -n openstack -o jsonpath={.spec.resources.limits.memory}" \
    --out-raw 64Mi
  stub_on kubectl "$PODS -o name" --out pod/bao-0
  stub_on kubectl "$LIMITS" --out 'openbao=64Mi'$'\n''config-reloader=64Mi'
  # The init container has terminated, the running one has no reason.
  stub_on kubectl "$REASONS" --out 'init-config Completed '$'\n''openbao  '
}

# rows_after <text>
# The answer of kubectl exec, which saves its stdin.
rows_after() {
  stub_on kubectl 'exec *' --exec '
IFS= read -r -d "" password || true
printf "%s" "$password" >"$STUB_DIR/state/stdin"
printf "%s\n" '"'$1'"
}

# run_checks <shell code>
# Sources the file the way the step 1 script of chainsaw-test.yaml does and
# runs the code.
run_checks() {
  run --separate-stderr with_stubs bash -c "set -euo pipefail

CP_NS=openstack
BARBICAN_BAO=$BAO
. '$LIB'
$1"
}

# sql_call <statement>
# The kubectl exec call of cp_sql, as the log holds it.
sql_call() {
  printf '%s %s\n' \
    'exec -i -n openstack openstack-db-0 -c mariadb -- sh -c export MYSQL_PWD; MYSQL_PWD="$(cat)"; exec mariadb -uroot -N -e "$1" sh' \
    "$1"
}

@test "cp_sql sends the root password over stdin and puts it on no command line" {
  run_checks 'cp_sql "SELECT 1"'
  assert_eq "cp_sql returns 0" 0 "$status"
  assert_eq "it prints the rows" 5 "$output"
  assert_eq "it reads the key the MariaDB names and runs the statement in the database pod" \
    "get secret mariadb-root -n openstack -o jsonpath={.data.root-password}
$(sql_call 'SELECT 1')" "$(stub_calls kubectl | tail -n 2)"
  assert_eq "the password comes over stdin" "$PASSWORD" "$(cat "$STUB_DIR/state/stdin")"
  assert_not_contains "no command line holds the password" "$(stub_calls)" "$PASSWORD"
}

@test "cp_sql returns 1 when the MariaDB has no keyRef" {
  stub_on kubectl 'get mariadb *'
  run_checks 'cp_sql "SELECT 1" || echo "cp_sql returned $?"'
  assert_eq "its caller goes on" 0 "$status"
  assert_eq "cp_sql returns 1 and prints no rows" "cp_sql returned 1" "$output"
  assert_eq "it says what is missing on stderr" \
    "ERROR: MariaDB openstack-db names no spec.rootPasswordSecretKeyRef" "$stderr"
  assert_eq "it reads no Secret and runs no statement" "" \
    "$(stub_calls_matching '^kubectl (get secret|exec) ')"
}

@test "cp_sql returns 1 when the Secret has no password" {
  # A keyRef without a key means the key password, which this Secret lacks.
  stub_on kubectl 'get mariadb *.key}'
  stub_on kubectl 'get secret mariadb-root -n openstack -o jsonpath={.data.password}'
  run_checks 'cp_sql "SELECT 1" || echo "cp_sql returned $?"'
  assert_eq "its caller goes on" 0 "$status"
  assert_eq "cp_sql returns 1 and prints no rows" "cp_sql returned 1" "$output"
  assert_eq "it names the Secret and the key on stderr" \
    "ERROR: the MariaDB root Secret mariadb-root carries no password" "$stderr"
  assert_eq "it runs no statement" "" "$(stub_calls_matching '^kubectl exec ')"
}

@test "added vault_index rows pass" {
  run_checks 'assert_vault_index_rows_added 2'
  assert_eq "the check exits 0" 0 "$status"
  assert_eq "it says how many rows the Job added" \
    "OK: the Job's Barbican writes recorded 3 vault_index rows (5 in total)" "$output"
  assert_eq "it counts the vault_index rows" \
    "$(sql_call "SELECT COUNT(*) FROM barbican.secret_store_metadata WHERE \`key\` = 'vault_index'")" \
    "$(stub_calls kubectl | grep '^exec ')"
}

@test "no added vault_index row fails" {
  run_checks 'assert_vault_index_rows_added 5'
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "it names both counts" \
    "ERROR: barbican.secret_store_metadata holds 5 vault_index rows after the Job and 5 before it; the Barbican image recorded no OpenBao storage index for the Job's writes" \
    "$output"
}

@test "a row count that is no number fails" {
  rows_after NULL
  run_checks 'assert_vault_index_rows_added 2'
  assert_eq "a count after the Job that is no number exits 1" 1 "$status"
  assert_eq "it prints both counts" \
    "ERROR: counting vault_index rows returned '2' before and 'NULL' after the Job, not two numbers" \
    "$output"

  rows_after 5
  run_checks 'assert_vault_index_rows_added ""'
  assert_eq "an empty count before the Job exits 1" 1 "$status"
  assert_eq "it prints both counts again" \
    "ERROR: counting vault_index rows returned '' before and '5' after the Job, not two numbers" \
    "$output"
}

@test "a store whose containers run under the limit passes" {
  run_checks assert_secret_store_sizing
  assert_eq "the check exits 0" 0 "$status"
  assert_eq "it reports the limit, the containers and that none was OOMKilled" \
    "$STORED
$LIMITED
OK: no container of the dedicated OpenBaoCluster $BAO was OOMKilled" "$output"
}

# check_sizing_fails <pattern> <answer> <expected output>
# The sizing check exits 1 with the output when kubectl answers calls that
# match the pattern with the answer.
check_sizing_fails() {
  stub_on kubectl "$1" --out "$2"
  run_checks assert_secret_store_sizing
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "it says what is wrong and stops there" "$3" "$output"
}
bats_test_function --description "a cluster that stores no memory limit fails the sizing check" -- \
  check_sizing_fails 'get openbaoclusters.openbao.org *' '' \
  "ERROR: dedicated OpenBaoCluster $BAO returns no spec.resources.limits.memory; the CRD pruned the projected sizing"
bats_test_function --description "a cluster without a pod fails the sizing check" -- \
  check_sizing_fails '* -o name' '' \
  "$STORED
ERROR: no pod of the dedicated OpenBaoCluster $BAO"
bats_test_function --description "a container with another limit fails the sizing check" -- \
  check_sizing_fails "$LIMITS" 'openbao=64Mi'$'\n''config-reloader=164Mi' \
  "$STORED
ERROR: a container of the dedicated OpenBaoCluster $BAO does not run under the projected 64Mi memory limit:
openbao=64Mi
config-reloader=164Mi"
bats_test_function --description "an OOMKilled container fails the sizing check" -- \
  check_sizing_fails "$REASONS" 'openbao  OOMKilled' \
  "$STORED
$LIMITED
ERROR: a container of the dedicated OpenBaoCluster $BAO was OOMKilled under its 64Mi limit:
openbao  OOMKilled"
