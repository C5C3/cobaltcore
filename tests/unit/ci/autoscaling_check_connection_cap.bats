#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-autoscaling/check-connection-cap.sh, which shows that a
# service child at its HPA maximum fits the connection caps of its SQL users:
#   - a fleet at its maximum passes, with a user at its cap, and a pod on its
#     way out does not count
#   - each check exits 1 with a reason of its own: the number of HPAs, the
#     ready replicas, the readiness of each pod, the MariaDB connections of
#     each pod, the User CR with its cap, the cap MariaDB enforces, the live
#     connections, and MySQL error 1226 in a current or previous log
#   - a single argument exits 2
#
# The script runs mariadb-sql.sh from its own directory, so each test runs a
# copy of it under tests/e2e-autoscaling/ of a temporary tree, beside a fake
# mariadb-sql.sh. kubectl is a fake too. The Python code that counts the
# connections in a pod is not run: the fake answers with a number.
#
# The tests need jq and Bash 4.
#
# Usage: bin/bats tests/unit/ci/autoscaling_check_connection_cap.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SELECTOR='app.kubernetes.io/name=demo,app.kubernetes.io/instance=cp-demo'
# The options of both lists as a pattern for stub_on, with the query that
# prints one name per line. Another query gets no answer.
LIST_NAMES='-n openstack -l app.kubernetes.io/instance=cp-demo -o jsonpath={range .items\[\*\]}{.metadata.name}{"\\n"}{end}'

# The child cp-demo has the HPA demo-scaler, whose target demo-api runs its
# maximum of 2 ready pods, while demo-api-old is on its way out. Its SQL user
# cp-demo holds all 20 connections of its cap. The pod of a Job belongs to the
# child as well, and no pod has a previous container.
setup() {
  require_tool jq
  if [ "${BASH_VERSINFO[0]}" -lt 4 ]; then
    skip "bash $BASH_VERSION cannot run the script, which needs Bash 4"
  fi

  local tree="$BATS_TEST_TMPDIR/tests/e2e-autoscaling"
  mkdir -p "$tree"
  SCRIPT="$tree/check-connection-cap.sh"
  cp "$PROJECT_ROOT/tests/e2e-autoscaling/check-connection-cap.sh" "$SCRIPT"

  stub_on kubectl "get hpa $LIST_NAMES" --out demo-scaler
  stub_on kubectl 'get hpa demo-scaler -n openstack -o jsonpath={.spec.scaleTargetRef.name}' --out-raw demo-api
  stub_on kubectl 'get hpa demo-scaler -n openstack -o jsonpath={.spec.maxReplicas}' --out-raw 2
  stub_on kubectl 'get deployment demo-api -n openstack -o jsonpath={.status.readyReplicas}' --out-raw 2
  stub_on kubectl 'get deployment demo-api -n openstack -o json' --out \
    '{"spec":{"selector":{"matchLabels":{"app.kubernetes.io/name":"demo","app.kubernetes.io/instance":"cp-demo"}}}}'
  fleet "$(pod demo-api-a true)" "$(pod demo-api-b true)" \
    "$(pod demo-api-old false ',"deletionTimestamp":"2026-01-01T00:00:00Z"')"
  stub_on kubectl 'exec -n openstack demo-api-? -c api -- python3 -c *' --out 3
  stub_on kubectl 'get users.k8s.mariadb.com cp-demo* -n openstack'
  stub_on kubectl 'get users.k8s.mariadb.com cp-demo -n openstack -o jsonpath={.spec.maxUserConnections}' --out-raw 20
  stub_on kubectl "get pods $LIST_NAMES" --out $'demo-api-a\ndemo-api-b\ndemo-flush-1'
  stub_on kubectl 'logs -n openstack * --all-containers --prefix --previous=false' --out '[pod/demo/api] GET /v1 200'
  stub_on kubectl 'logs -n openstack * --all-containers --prefix --previous=true' --rc 1 \
    --err 'Error from server (BadRequest): previous terminated container not found'

  stub_on mariadb-sql.sh "SELECT max_user_connections FROM mysql.user WHERE User='cp-demo'" --out 20
  stub_on mariadb-sql.sh "SELECT COUNT(\*) FROM information_schema.PROCESSLIST WHERE USER='cp-demo'" --out 20
  ln -s "$STUB_DIR/bin/mariadb-sql.sh" "$tree/mariadb-sql.sh"
}

# pod <name> <ready> [<more metadata>]: one pod as JSON.
pod() {
  printf '{"metadata":{"name":"%s"%s},"spec":{"containers":[{"name":"api"}]},' "$1" "${3:-}"
  printf '"status":{"containerStatuses":[{"name":"api","ready":%s,"restartCount":4}]}}' "$2"
}

# fleet <pod>...: the pods the Deployment selects, without those of Jobs.
fleet() {
  stub_on kubectl "get pods -n openstack -l $SELECTOR,!job-name -o json" --out \
    "{\"items\":[$(IFS=, && printf '%s' "$*")]}"
}

# run_script [<argument>...]: run the copy, by default for the SQL user
# cp-demo.
run_script() {
  [ "$#" -gt 0 ] || set -- cp-demo cp-demo
  run --separate-stderr with_stubs env TMPDIR="$BATS_TEST_TMPDIR" bash "$SCRIPT" "$@"
}

# assert_refused <message> [<last line of stdout>]: the script exits 1 with
# the message after that line, or after no line at all.
assert_refused() {
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the reason" "ERROR: $1" "$stderr"
  assert_eq "it got as far as expected" "${2:-}" "$(sed -n '$p' <<<"$output")"
}

@test "a fleet at its maximum exits 0, without the terminating pod" {
  stub_on kubectl 'get users.k8s.mariadb.com cp-demo-api -n openstack -o jsonpath={.spec.maxUserConnections}' --out-raw 40
  stub_on mariadb-sql.sh "SELECT max_user_connections FROM mysql.user WHERE User='cp-demo-api'" --out 40
  stub_on mariadb-sql.sh "SELECT COUNT(\*) FROM information_schema.PROCESSLIST WHERE USER='cp-demo-api'" --out 7
  run_script cp-demo cp-demo-api cp-demo
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it reports the two pods and both users" \
    'pod demo-api-a: api ready=true restarts=4
pod demo-api-b: api ready=true restarts=4
pod demo-api-a: 3 ESTABLISHED connection(s) to port 3306
pod demo-api-b: 3 ESTABLISHED connection(s) to port 3306
cp-demo-api: 7 live connection(s), cap 40
cp-demo: 20 live connection(s), cap 20
OK: cp-demo at its HPA maximum (2 pods): cp-demo-api=7/40 cp-demo=20/20' "$output"
  assert_eq "nothing goes to stderr" "" "$stderr"
  assert_eq "it reads both logs of every pod of the child" \
    'kubectl logs -n openstack demo-api-a --all-containers --prefix --previous=false
kubectl logs -n openstack demo-api-a --all-containers --prefix --previous=true
kubectl logs -n openstack demo-api-b --all-containers --prefix --previous=false
kubectl logs -n openstack demo-api-b --all-containers --prefix --previous=true
kubectl logs -n openstack demo-flush-1 --all-containers --prefix --previous=false
kubectl logs -n openstack demo-flush-1 --all-containers --prefix --previous=true' \
    "$(stub_calls_matching '^kubectl logs ')"
}

# check_hpas <number> <names>
check_hpas() {
  stub_on kubectl "get hpa $LIST_NAMES" --out "$2"
  run_script
  assert_refused "found $1 HPAs for cp-demo, want 1"
}
bats_test_function --description "a child without an HPA exits 1" -- check_hpas 0 ''
bats_test_function --description "a child with two HPAs exits 1" -- check_hpas 2 $'demo-scaler\ndemo-scaler-2'

@test "one argument exits 2 without a call" {
  run_script cp-demo
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "the usage goes to stderr" "usage: $SCRIPT <child-cr> <sql-user>..." "$stderr"
  assert_eq "nothing is called" "" "$(stub_calls)"
}

# check_ready_replicas <status.readyReplicas> <number the script reports>
check_ready_replicas() {
  stub_on kubectl 'get deployment demo-api -n openstack -o jsonpath=*' --out-raw "$1"
  run_script
  assert_refused "demo-api has $2 ready replicas, want 2 (the HPA maximum)"
}
bats_test_function --description "fewer ready replicas than the maximum exit 1" -- check_ready_replicas 1 1
bats_test_function --description "a Deployment that reports no ready replicas has 0 of them" -- check_ready_replicas '' 0

@test "a pod that is not ready exits 1" {
  fleet "$(pod demo-api-a true)" "$(pod demo-api-b false)"
  run_script
  assert_refused "pod demo-api-b is not ready" "pod demo-api-b: api ready=false restarts=4"
}

@test "a pod without container statuses is not ready" {
  fleet "$(pod demo-api-a true)" '{"metadata":{"name":"demo-api-b"},"status":{}}'
  run_script
  assert_refused "pod demo-api-b is not ready" "pod demo-api-b: "
}

@test "a pod without a MariaDB connection exits 1" {
  stub_on kubectl 'exec -n openstack demo-api-b *' --out 0
  run_script
  assert_refused "pod demo-api-b holds no MariaDB connection" \
    "pod demo-api-b: 0 ESTABLISHED connection(s) to port 3306"
}

@test "a pod whose connections cannot be read exits 1" {
  stub_on kubectl 'exec -n openstack demo-api-b *' --rc 1 --err 'error: container not found ("api")'
  run_script
  assert_refused 'cannot read the connections of pod demo-api-b: error: container not found ("api")' \
    "pod demo-api-a: 3 ESTABLISHED connection(s) to port 3306"
}

# The last line of the checks that come before those of a SQL user.
POD_LINE='pod demo-api-b: 3 ESTABLISHED connection(s) to port 3306'

@test "a SQL user without a User CR exits 1" {
  stub_on kubectl 'get users.k8s.mariadb.com cp-demo -n openstack' --rc 1 --err 'Error from server (NotFound)'
  run_script
  assert_refused "User cp-demo not found in openstack" "$POD_LINE"
}

# check_no_cap <spec.maxUserConnections>
check_no_cap() {
  stub_on kubectl 'get users.k8s.mariadb.com cp-demo -n openstack -o *' --out-raw "$1"
  run_script
  assert_refused "User cp-demo carries no maxUserConnections" "$POD_LINE"
}
bats_test_function --description "a User CR without a cap exits 1" -- check_no_cap ''
bats_test_function --description "a User CR with a cap of 0 exits 1" -- check_no_cap 0

# check_enforced <max_user_connections in MariaDB> <figure the script reports>
check_enforced() {
  stub_on mariadb-sql.sh 'SELECT max_user_connections *' --out "$1"
  run_script
  assert_refused "cp-demo: MariaDB enforces $2, the User CR says 20" "$POD_LINE"
}
bats_test_function --description "a cap that MariaDB enforces with another figure exits 1" -- check_enforced 200 200
bats_test_function --description "a cap that MariaDB does not know exits 1" -- check_enforced '' nothing

@test "a user above its cap exits 1" {
  stub_on mariadb-sql.sh 'SELECT COUNT(\*) *' --out 21
  run_script
  assert_refused "cp-demo holds 21 connections, above its cap of 20" \
    "cp-demo: 21 live connection(s), cap 20"
}

@test "a failed query exits 1 with its message" {
  stub_on mariadb-sql.sh 'SELECT COUNT(\*) *' --rc 1 --err 'ERROR 2002 (HY000): cannot connect'
  run_script
  assert_refused "MariaDB query failed: ERROR 2002 (HY000): cannot connect" "$POD_LINE"
}

# check_error_1226 <pod> <previous> <log line>
check_error_1226() {
  stub_on kubectl "logs -n openstack $1 * --previous=$2" --out "[pod/$1/api] start"$'\n'"$3"
  run_script
  assert_refused "cp-demo hit MySQL error 1226" "$3"
  assert_contains "it prints the matching line of the log alone" "$output" \
    "cp-demo: 20 live connection(s), cap 20"$'\n'"$3"
}
bats_test_function --description "error 1226 in the current log of a pod exits 1" -- \
  check_error_1226 demo-api-b false '[pod/demo-api-b/api] (1226, "too many connections")'
bats_test_function --description "error 1226 in the previous log of a Job's pod exits 1" -- \
  check_error_1226 demo-flush-1 true "[pod/demo-flush-1/job] exceeded the 'max_user_connections' resource"
