#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/cinder/broker-vhost.sh, which gives a suite a vhost on the
# shared broker and the Secret with its transport URL:
#   - create adds the vhost, then gives the default user all permissions on
#     it, then applies the Secret with the user's credentials in the URL
#   - a missing verb, an unknown verb and a wrong number of arguments exit 2
#     and call nothing
#   - create exits 1 when the broker names no default user, and when the
#     Secret of that user lacks the username or the password
#   - a refused add_vhost ends create before it writes anything
#   - delete removes the vhost, takes an absent one as removed, and exits 1
#     with a warning after any other failure
#
# kubectl is a fake, rabbitmqctl in the broker pod included. It answers the
# dry run of the Secret with a line that names it, and keeps what it is told
# to apply.
#
# Usage: bin/bats tests/unit/ci/cinder_broker_vhost.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e/cinder/broker-vhost.sh"
GET_USER='get rabbitmqcluster shared-rabbitmq -n openstack -o jsonpath={.status.defaultUser.secretReference.name}'
GET_FIELD='get secret rabbit-user -n openstack -o jsonpath={.data.'
CTL='exec -n openstack shared-rabbitmq-server-0 -c rabbitmq -- rabbitmqctl'
CREATE_SECRET='create secret generic cinder-a-messaging --namespace cinder-ns'

# A broker whose default user is default_user_x with the password pw-x, and
# which accepts every rabbitmqctl call.
setup() {
  stub_on kubectl "$GET_USER" --out-raw rabbit-user
  stub_on kubectl "${GET_FIELD}username}" --out-raw "$(printf default_user_x | base64)"
  stub_on kubectl "${GET_FIELD}password}" --out-raw "$(printf pw-x | base64)"
  stub_on kubectl "$CTL *" --out 'rabbitmqctl: done'
  stub_on kubectl "$CREATE_SECRET *" --out 'manifest of cinder-a-messaging'
  stub_on kubectl 'apply -f -' --exec 'cat >"$STUB_DIR/state/applied"; echo "secret applied"'
}

run_script() {
  run --separate-stderr with_stubs bash "$SCRIPT" "$@"
}

run_create() {
  run_script create cinder-a cinder-a-messaging cinder-ns
}

@test "create adds the vhost, sets the permissions and applies the Secret" {
  run_create
  assert_eq "create exits 0" 0 "$status"
  assert_eq "it ends with the vhost and its Secret" 'rabbitmqctl: done
rabbitmqctl: done
secret applied
OK: vhost cinder-a carries cinder-ns/cinder-a-messaging' "$output"
  assert_eq "it makes these calls before it applies the Secret" "$GET_USER
${GET_FIELD}username}
${GET_FIELD}password}
$CTL add_vhost cinder-a
$CTL set_permissions -p cinder-a default_user_x .* .* .*" "$(stub_calls kubectl | sed -n 1,5p)"
  # The two sides of the pipe log their calls in either order.
  assert_eq "it renders the Secret with the transport URL and applies it" 'apply -f -
create secret generic cinder-a-messaging --namespace cinder-ns --from-literal=transport_url=rabbit://default_user_x:pw-x@shared-rabbitmq.openstack.svc.cluster.local:5672/cinder-a --dry-run=client -o yaml' \
    "$(stub_calls kubectl | sed 1,5d | LC_ALL=C sort)"
  assert_eq "the rendered Secret is what it applies" "manifest of cinder-a-messaging" \
    "$(cat "$STUB_DIR/state/applied")"
}

check_usage() {
  run_script "$@"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "both usage lines go to stderr" \
    "usage: broker-vhost.sh create <vhost> <secret-name> <namespace>
       broker-vhost.sh delete <vhost>" "$stderr"
  assert_eq "nothing goes to stdout" "" "$output"
  assert_eq "kubectl is not called" "" "$(stub_calls kubectl)"
}
bats_test_function --description "no verb exits 2 without a call" -- check_usage
bats_test_function --description "an unknown verb exits 2 without a call" -- check_usage list
bats_test_function --description "create with one argument too few exits 2 without a call" -- \
  check_usage create cinder-a cinder-a-messaging
bats_test_function --description "create with one argument too many exits 2 without a call" -- \
  check_usage create cinder-a cinder-a-messaging cinder-ns more
bats_test_function --description "delete without a vhost exits 2 without a call" -- check_usage delete
bats_test_function --description "delete with two vhosts exits 2 without a call" -- \
  check_usage delete cinder-a cinder-b

@test "create exits 1 when the broker names no default user" {
  stub_on kubectl "$GET_USER" --out-raw ''
  run_create
  assert_eq "create exits 1" 1 "$status"
  assert_eq "it names the field" \
    "ERROR: shared-rabbitmq has no status.defaultUser.secretReference.name" "$stderr"
  assert_eq "it makes no other call" "$GET_USER" "$(stub_calls kubectl)"
}

check_missing_field() {
  stub_on kubectl "${GET_FIELD}$1}" --out-raw ''
  run_create
  assert_eq "create exits 1" 1 "$status"
  assert_eq "it names the Secret" \
    "ERROR: default-user Secret rabbit-user lacks username or password" "$stderr"
  assert_eq "it stops after it read both fields" "$GET_USER
${GET_FIELD}username}
${GET_FIELD}password}" "$(stub_calls kubectl)"
}
for field in username password; do
  bats_test_function --description "create exits 1 for a default user Secret without a $field" -- \
    check_missing_field "$field"
done
unset field

@test "a refused add_vhost stops create" {
  stub_on kubectl "$CTL add_vhost *" --rc 3 --err 'Error: the broker refuses the vhost'
  run_create
  assert_eq "create exits with the status of kubectl" 3 "$status"
  assert_eq "the broker's message reaches stderr" 'Error: the broker refuses the vhost' "$stderr"
  assert_eq "the refused call is the last one" "$CTL add_vhost cinder-a" \
    "$(stub_calls kubectl | sed -n '$p')"
  assert_eq "nothing goes to stdout" "" "$output"
}

@test "delete removes the vhost" {
  run_script delete cinder-a
  assert_eq "delete exits 0" 0 "$status"
  assert_eq "it prints what rabbitmqctl says and that the vhost is gone" 'rabbitmqctl: done
OK: vhost cinder-a deleted' "$output"
  assert_eq "it makes one call" "$CTL delete_vhost cinder-a" "$(stub_calls kubectl)"
}

@test "delete takes an absent vhost as removed" {
  stub_on kubectl "$CTL delete_vhost *" --rc 70 --err 'Error: {:error, {:no_such_vhost, "cinder-a"}}'
  run_script delete cinder-a
  assert_eq "delete exits 0" 0 "$status"
  assert_eq "it says that the vhost was absent" "OK: vhost cinder-a was already absent" "$output"
  assert_eq "what rabbitmqctl says goes to stderr" \
    'Error: {:error, {:no_such_vhost, "cinder-a"}}' "$stderr"
}

@test "any other failure of delete exits 1 with a warning" {
  stub_on kubectl "$CTL delete_vhost *" --rc 69 --err 'Error: unable to connect to the node'
  run_script delete cinder-a
  assert_eq "delete exits 1" 1 "$status"
  assert_eq "the warning follows what rabbitmqctl says" 'Error: unable to connect to the node
WARNING: vhost cinder-a was not deleted on shared-rabbitmq: see the rabbitmqctl output above' "$stderr"
  assert_eq "nothing goes to stdout" "" "$output"
}
