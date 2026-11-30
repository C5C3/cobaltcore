#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-ovn-overlay/fabric-advertised-route/routers.sh, which
# writes the two logical routers of the suite into the OVN Northbound
# database: the calls of up and down, the order up depends on, the sync that
# fails, and the usage errors.
#
# The script runs in place with bash, as the suite runs it in its client Pod,
# against a fake ovn-nbctl. The fake accepts every call, so the tests compare
# the arguments and do not cover what OVN makes of them. The variable
# NB_ADDRESS names no real database.
#
# Usage: bin/bats tests/unit/lab/ovn_fabric_routers.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e-ovn-overlay/fabric-advertised-route/routers.sh"
# What nb() of the script puts in front of the arguments of every call.
CONNECTION="--db=ssl:nb.example:6641 -p /certs/tls.key -c /certs/tls.crt -C /certs/ca.crt --timeout=30"

setup() {
  export NB_ADDRESS=ssl:nb.example:6641
  stub_on ovn-nbctl '*'
}

run_routers() {
  run --separate-stderr with_stubs bash "$SCRIPT" "$@"
}

# nb_calls: print the calls without the connection arguments. A call that does
# not start with them keeps its arguments, so no comparison below accepts it.
nb_calls() {
  local call
  while IFS= read -r call; do
    printf '%s\n' "${call#"$CONNECTION "}"
  done <<EOF
$(stub_calls ovn-nbctl)
EOF
}

@test "up makes 16 calls with the connection arguments and binds both routers to the chassis" {
  local call calls
  run_routers up sys-1
  assert_eq "up exits 0" 0 "$status"
  assert_eq "it makes 16 calls" 16 "$(stub_calls ovn-nbctl | wc -l | tr -d ' ')"
  while IFS= read -r call; do
    soft assert_starts_with "the call starts with the connection arguments" "$call" "$CONNECTION "
  done <<EOF
$(stub_calls ovn-nbctl)
EOF
  calls="$(nb_calls)"
  assert_eq "it creates both routers, each with the chassis and its VRF id" \
    "lr-add lr-adv -- set Logical_Router lr-adv options:chassis=sys-1 options:dynamic-routing=true options:dynamic-routing-redistribute=static options:dynamic-routing-vrf-id=42
lr-add lr-learn -- set Logical_Router lr-learn options:chassis=sys-1 options:dynamic-routing=true options:dynamic-routing-vrf-id=10" \
    "$(grep '^lr-add ' <<<"$calls")"
  assert_eq "it creates the port of lr-adv, and a switch that connects each of the three ports" \
    "lrp-add lr-adv lrp-adv 00:00:5e:00:53:01 203.0.113.1/24 2001:db8:113::1/64
ls-add ls-adv -- lsp-add ls-adv ls-adv-lrp -- lsp-set-type ls-adv-lrp router -- lsp-set-addresses ls-adv-lrp router -- lsp-set-options ls-adv-lrp router-port=lrp-adv
ls-add ls-fab1 -- lsp-add ls-fab1 ls-fab1-lrp -- lsp-set-type ls-fab1-lrp router -- lsp-set-addresses ls-fab1-lrp router -- lsp-set-options ls-fab1-lrp router-port=lrp-fab1
ls-add ls-fab2 -- lsp-add ls-fab2 ls-fab2-lrp -- lsp-set-type ls-fab2-lrp router -- lsp-set-addresses ls-fab2-lrp router -- lsp-set-options ls-fab2-lrp router-port=lrp-fab2" \
    "$(grep -E '^(lrp-add lr-adv|ls-add) ' <<<"$calls")"
}

@test "up writes the two announceable routes and the two baits" {
  run_routers up sys-1
  assert_eq "up exits 0" 0 "$status"
  assert_eq "lr-adv has these four routes" "lr-route-add lr-adv 198.51.100.10/32 203.0.113.2
lr-route-add lr-adv 2001:db8::10/128 2001:db8:113::2
lr-route-add lr-adv 203.0.113.10/32 203.0.113.2
lr-route-add lr-adv 2001:db8:0:1::10/128 2001:db8:113::2" "$(nb_calls | grep '^lr-route-add ')"
}

@test "up names each peer bridge on its port of lr-learn" {
  run_routers up sys-1
  assert_eq "up exits 0" 0 "$status"
  assert_eq "each port of lr-learn has the name of its bridge" \
    "lrp-add lr-learn lrp-fab1 00:00:5e:00:53:11 -- set Logical_Router_Port lrp-fab1 options:dynamic-routing-port-name=br-fab1
lrp-add lr-learn lrp-fab2 00:00:5e:00:53:12 -- set Logical_Router_Port lrp-fab2 options:dynamic-routing-port-name=br-fab2" \
    "$(nb_calls | grep '^lrp-add lr-learn ')"
}

@test "up sets maintain-vrf on the three ports last, after the sync" {
  run_routers up sys-1
  assert_eq "up exits 0" 0 "$status"
  assert_eq "the sync and the three maintain-vrf calls are the last four" "--wait=hv sync
set Logical_Router_Port lrp-adv options:dynamic-routing-maintain-vrf=true
set Logical_Router_Port lrp-fab1 options:dynamic-routing-maintain-vrf=true
set Logical_Router_Port lrp-fab2 options:dynamic-routing-maintain-vrf=true" \
    "$(nb_calls | tail -n 4)"
  assert_eq "there is no other maintain-vrf call" 3 \
    "$(nb_calls | grep -c 'dynamic-routing-maintain-vrf')"
}

@test "a failed sync exits 1 without a maintain-vrf call" {
  stub_on ovn-nbctl '* --wait=hv sync' --rc 1 --err 'ovn-nbctl: timeout expired'
  run_routers up sys-1
  assert_eq "up exits 1" 1 "$status"
  assert_eq "the error of ovn-nbctl reaches stderr" 'ovn-nbctl: timeout expired' "$stderr"
  assert_eq "the sync is the last call" "--wait=hv sync" "$(nb_calls | tail -n 1)"
  assert_not_contains "no call sets maintain-vrf" "$(nb_calls)" 'dynamic-routing-maintain-vrf'
}

@test "down deletes the two routers and the three switches with --if-exists and nothing else" {
  run_routers down
  assert_eq "down exits 0" 0 "$status"
  assert_eq "it makes these five calls" "--if-exists lr-del lr-adv
--if-exists lr-del lr-learn
--if-exists ls-del ls-adv
--if-exists ls-del ls-fab1
--if-exists ls-del ls-fab2" "$(nb_calls)"
}

check_usage() {
  run_routers "$@"
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "stderr is the usage" "usage: routers.sh up <system-id> | down" "$stderr"
  assert_eq "it makes no call" "" "$(stub_calls)"
}
bats_test_function --description "no verb exits 2 with the usage" -- check_usage
bats_test_function --description "an unknown verb exits 2 with the usage" -- check_usage sideways

check_up_usage() {
  run_routers up "$@"
  assert_nonzero_exit "up fails" "$status"
  assert_contains "stderr holds the usage of up" "$stderr" "usage: routers.sh up <system-id>"
  assert_not_contains "which is not the one of the script" "$stderr" "| down"
  assert_eq "it makes no call" "" "$(stub_calls)"
}
bats_test_function --description "up without a system ID fails with its usage" -- check_up_usage
bats_test_function --description "up with an empty system ID fails with its usage" -- check_up_usage ''
