#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-chaos/diagnostics.sh, which the catch blocks of the chaos
# suites run, against a stub kubectl:
#   - what the modes baseline and chaos dump, and in which order
#   - the options for the dependency pods, the logs, the kind of the CR and
#     the ExternalSecrets
#   - a kubectl that fails on every call, which must not end the dump
#   - a missing argument, an unknown option and an unknown mode
#
# Each kubectl rule matches the whole call, so a call with another namespace
# or selector prints the error of the stub instead of its answer. The cut
# after the last 30 events is left out. Needs no other tool.
#
# Usage: bin/bats tests/unit/ci/chaos_diagnostics.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e-chaos/diagnostics.sh"

setup() {
  stub_on kubectl 'get keystone keystone-chaos -n chaos-suite -o yaml' --out 'the Keystone'
  stub_on kubectl 'get pods -n chaos-suite -o name' --out "pod/api-a
pod/api-b"
  stub_on kubectl 'get podchaos,networkchaos -n chaos-suite -o wide' --out 'the experiments'
  stub_on kubectl 'get events -n chaos-suite --sort-by=.lastTimestamp' --out 'the events'
  stub_on kubectl 'get pods -n chaos-suite -l app=db -o wide' --out 'the db pods in chaos-suite'
  stub_on kubectl 'get pods -n chaos-suite -l app=db -o name' --out pod/db-0
  stub_on kubectl 'logs -n chaos-suite pod/* --all-containers --tail=60' --exec 'echo "the log of $4"'
  stub_on kubectl 'logs -n chaos-suite pod/* --all-containers --tail=60 --previous' \
    --exec 'echo "the previous log of $4"'
}

# run_diagnostics [<argument>...]
# Runs the script with a namespace other than openstack, its fallback for the
# dependency pods.
run_diagnostics() {
  run --separate-stderr with_stubs env NAMESPACE=chaos-suite bash "$SCRIPT" "$@"
}

# --- (a) baseline ---
@test "baseline dumps the CR, the log of every pod and the events" {
  run_diagnostics baseline keystone-chaos
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it prints the three parts" "=== CR status (keystone/keystone-chaos) ===
the Keystone
=== All pod logs ===
--- pod/api-a ---
the log of pod/api-a
--- pod/api-b ---
the log of pod/api-b
=== Events ===
the events" "$output"
}

# --- (b) the dependency pods ---
check_dep_ns() {
  stub_on kubectl 'get pods -n shared-services -l app=db -o wide' --out 'the db pods in shared-services'
  run_diagnostics "$1" keystone-chaos --dep-label=app=db --dep-ns=shared-services
  assert_eq "it exits 0" 0 "$status"
  assert_contains "it lists the pods of that namespace" "$output" "
=== Dependency pod status ===
the db pods in shared-services
==="
}

check_dep_ns_default() {
  run_diagnostics "$1" keystone-chaos --dep-label=app=db
  assert_eq "it exits 0" 0 "$status"
  assert_contains "it lists the pods of NAMESPACE" "$output" "
=== Dependency pod status ===
the db pods in chaos-suite
==="
}
for mode in baseline chaos; do
  bats_test_function --description "$mode lists the pods of --dep-label in --dep-ns" -- \
    check_dep_ns "$mode"
  bats_test_function --description "$mode lists the pods of --dep-label in NAMESPACE without --dep-ns" -- \
    check_dep_ns_default "$mode"
done

# --- (c) chaos ---
@test "chaos dumps the experiments and the current and previous logs" {
  run_diagnostics chaos keystone-chaos --dep-label=app=db
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it prints all parts, with the logs of the dependency pods" \
    "=== CR status (keystone/keystone-chaos) ===
the Keystone
=== Dependency pod status ===
the db pods in chaos-suite
=== Chaos Mesh experiment status ===
the experiments
=== Pod logs (current + previous) ===
--- pod/db-0 ---
the log of pod/db-0
the previous log of pod/db-0
=== Events ===
the events" "$output"
}

@test "chaos takes the logs from --log-label, not from --dep-label" {
  stub_on kubectl 'get pods -n chaos-suite -l app=api -o name' --out pod/api-a
  run_diagnostics chaos keystone-chaos --dep-label=app=db --log-label=app=api
  assert_eq "it exits 0" 0 "$status"
  assert_contains "it still lists the dependency pods" "$output" "the db pods in chaos-suite"
  assert_contains "it prints the logs of the labelled pod alone" "$output" \
    "=== Pod logs (current + previous) ===
--- pod/api-a ---
the log of pod/api-a
the previous log of pod/api-a
=== Events ==="
}

@test "--cr-kind names the kind of the CR" {
  stub_on kubectl 'get horizon horizon-chaos -n chaos-suite -o yaml' --out 'the Horizon'
  run_diagnostics chaos horizon-chaos --cr-kind=horizon
  assert_eq "it exits 0" 0 "$status"
  assert_starts_with "it dumps the Horizon" "$output" "=== CR status (horizon/horizon-chaos) ===
the Horizon
==="
}

# --- (d) --eso ---
@test "--eso adds the conditions of each ExternalSecret" {
  stub_on kubectl 'get externalsecrets -n chaos-suite -o wide' --out 'the ExternalSecrets'
  stub_on kubectl 'get externalsecrets -n chaos-suite -o name' --out "externalsecret/admin
externalsecret/db"
  stub_on kubectl 'get -n chaos-suite externalsecret/* -o jsonpath={.status.conditions}' \
    --exec 'printf "the conditions of %s" "$4"'
  run_diagnostics chaos keystone-chaos
  assert_eq "a run without it exits 0" 0 "$status"
  assert_contains "a run without it goes from the experiments to the events" "$output" \
    "the experiments
=== Events ==="

  run_diagnostics chaos keystone-chaos --eso
  assert_eq "it exits 0" 0 "$status"
  assert_contains "it prints the list and the conditions" "$output" \
    "=== ESO ExternalSecret conditions ===
the ExternalSecrets
--- externalsecret/admin ---
the conditions of externalsecret/admin
--- externalsecret/db ---
the conditions of externalsecret/db
=== Events ==="
}

# --- (e) a kubectl that fails ---
# check_failing_kubectl <mode> <calls that print their error> <headers>
check_failing_kubectl() {
  stub_on kubectl '*' --rc 1 --err 'the stub refuses the call'
  # A list of names breaks off after its first, so the calls per name fail too.
  stub_on kubectl 'get *-o name' --out object/first --rc 1
  run_diagnostics "$1" keystone-chaos --dep-label=app=db --eso
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it prints every header" "$3" "$(grep '^===' <<<"$output")"
  assert_eq "it goes on after each failed call" "$2" "$(grep -c '^the stub refuses the call$' <<<"$output")"
}
bats_test_function --description "baseline prints all headers and exits 0 when every kubectl call exits 1" -- \
  check_failing_kubectl baseline 4 "=== CR status (keystone/keystone-chaos) ===
=== All pod logs ===
=== Dependency pod status ===
=== Events ==="
bats_test_function --description "chaos prints all headers and exits 0 when every kubectl call exits 1" -- \
  check_failing_kubectl chaos 8 "=== CR status (keystone/keystone-chaos) ===
=== Dependency pod status ===
=== Chaos Mesh experiment status ===
=== ESO ExternalSecret conditions ===
=== Pod logs (current + previous) ===
=== Events ==="

# --- (f) the arguments ---
@test "a call without an argument fails with the usage text" {
  run_diagnostics
  assert_nonzero_exit "it fails" "$status"
  assert_contains "it prints the usage on stderr" "$stderr" \
    "Usage: diagnostics.sh <baseline|chaos> <cr-name> [options]"
  assert_eq "it prints nothing else" "" "$output"
  assert_eq "it makes no call" "" "$(stub_calls)"
}

@test "an unknown option exits 1 before any call" {
  run_diagnostics baseline keystone-chaos --bogus
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the option on stderr" "Unknown option: --bogus" "$stderr"
  assert_eq "it prints nothing else" "" "$output"
  assert_eq "it makes no call" "" "$(stub_calls)"
}

@test "an unknown mode exits 1 after the CR" {
  run_diagnostics recovery keystone-chaos
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the mode and the two it knows on stderr" \
    "Unknown mode: recovery (expected 'baseline' or 'chaos')" "$stderr"
  assert_eq "it printed the CR alone" "=== CR status (keystone/keystone-chaos) ===
the Keystone" "$output"
}
