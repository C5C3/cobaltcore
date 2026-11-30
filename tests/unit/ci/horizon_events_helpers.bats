#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e/horizon/events/events-helpers.sh, the helpers with which
# the horizon/events suite reads the override events of its Horizon CR:
#   - override_events prints the type, the count and the message of each
#     event of the CR, with count 1 for an event without one, and nothing
#     when there is no event
#   - wait_override_event returns on the first poll that shows the event,
#     polls again after an empty answer, and gives up after 60 s with the
#     events it read last
#   - a failed read of the events ends the step
#
# Each test sources the file under set -euo pipefail, as the steps of
# chainsaw-test.yaml do, with a kubectl fake that answers for the CR and its
# events. date moves on by 25 s per reading and sleep returns at once, so the
# wait makes two polls at most. The tests need jq.
#
# Usage: bin/bats tests/unit/ci/horizon_events_helpers.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LIB="$PROJECT_ROOT/tests/e2e/horizon/events/events-helpers.sh"
MESSAGE='spec.extraConfig overrides operator-owned keys: WEBROOT'
TAB=$'\t'
READ_EVENTS='get events -n openstack --field-selector reason=ExtraConfigOwnedKeyOverride,involvedObject.uid=0d9c-uid -o json'

setup() {
  require_tool jq
  stub_clock 25
  stub_on sleep '*'
  stub_on kubectl 'get horizon horizon-events -n openstack -o jsonpath={.metadata.uid}' --out-raw 0d9c-uid
  stub_on kubectl "$READ_EVENTS" --out "{\"items\":[
    {\"type\":\"Normal\",\"count\":3,\"message\":\"$MESSAGE\"},
    {\"type\":\"Warning\",\"message\":\"$MESSAGE\"}]}"
}

# run_step <shell code>
# Sources the helpers as a step does, runs the code, and prints a line when
# the step goes on after it.
run_step() {
  run --separate-stderr with_stubs bash -c "set -euo pipefail; . '$LIB'
$1
echo 'the step goes on'"
}

@test "override_events prints type, count and message, and count 1 without one" {
  run_step override_events
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it prints a line per event" \
    "Normal${TAB}3${TAB}$MESSAGE
Warning${TAB}1${TAB}$MESSAGE
the step goes on" "$output"
  assert_eq "it selects the events by the UID of the CR" "$READ_EVENTS" \
    "$(stub_calls kubectl | tail -n 1)"
}

@test "override_events prints nothing without an event" {
  stub_on kubectl "$READ_EVENTS" --out '{"items":[]}'
  run_step override_events
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it prints nothing" "the step goes on" "$output"
  assert_eq "it read the events" "$READ_EVENTS" "$(stub_calls kubectl | tail -n 1)"
}

@test "wait_override_event returns on the first poll" {
  run_step "wait_override_event '$MESSAGE'"
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it names the event" \
    "OK: Warning ExtraConfigOwnedKeyOverride event: $MESSAGE
the step goes on" "$output"
  assert_eq "it read the events once and did not sleep" "kubectl $READ_EVENTS" \
    "$(stub_calls_matching '^(kubectl get events|sleep) ')"
}

@test "wait_override_event polls again after an empty answer" {
  stub_on kubectl "$READ_EVENTS" --out '{"items":[]}' --times 1
  run_step "wait_override_event '$MESSAGE'"
  assert_eq "the step exits 0" 0 "$status"
  assert_eq "it names the event" \
    "OK: Warning ExtraConfigOwnedKeyOverride event: $MESSAGE
the step goes on" "$output"
  assert_eq "it slept between two reads" \
    "kubectl $READ_EVENTS
sleep 2
kubectl $READ_EVENTS" "$(stub_calls_matching '^(kubectl get events|sleep) ')"
}

@test "wait_override_event gives up after two reads and prints the events" {
  # Neither event counts: one is no Warning, the other names one more key.
  stub_on kubectl "$READ_EVENTS" --out "{\"items\":[
    {\"type\":\"Normal\",\"count\":3,\"message\":\"$MESSAGE\"},
    {\"type\":\"Warning\",\"message\":\"$MESSAGE; X\"}]}"
  run_step "wait_override_event '$MESSAGE'"
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "it names the event it missed and prints the ones it read" \
    "FAIL: no Warning ExtraConfigOwnedKeyOverride event with message '$MESSAGE' within 60 s
Normal${TAB}3${TAB}$MESSAGE
Warning${TAB}1${TAB}$MESSAGE; X" "$output"
  assert_eq "it read the events twice and slept after each read" \
    "kubectl $READ_EVENTS
sleep 2
kubectl $READ_EVENTS
sleep 2" "$(stub_calls_matching '^(kubectl get events|sleep) ')"
}

@test "a failing events read ends the step" {
  stub_on kubectl "$READ_EVENTS" --rc 1 --err 'Error from server (Forbidden): the stub refuses the read'
  run_step "wait_override_event '$MESSAGE'"
  assert_eq "the step exits 1" 1 "$status"
  assert_eq "the error of kubectl reaches stderr" \
    "Error from server (Forbidden): the stub refuses the read" "$stderr"
  assert_eq "the wait prints nothing, and the step ends there" "" "$output"
  assert_eq "it read the events once and did not poll again" "kubectl $READ_EVENTS" \
    "$(stub_calls_matching '^(kubectl get events|sleep) ')"
}
