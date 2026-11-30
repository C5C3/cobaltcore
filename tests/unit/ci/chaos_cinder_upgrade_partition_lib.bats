#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the hold of the Cinder upgrade partition suite
# (tests/e2e-chaos/cinder-upgrade-db-partition/probe-lib.sh) against a stub
# kubectl: the rank of each upgrade phase, a phase held for its 90 seconds,
# and each reason hold_phase gives up for, before it saw a Running pod of the
# phase Job and during the hold.
#
# The sleep stub returns at once, and each read of the clock moves it on by
# 100 seconds, so a hold ends after its first round. The test of the length of
# the hold takes steps of 40 seconds instead. Needs no other tool.
#
# Usage: bin/bats tests/unit/ci/chaos_cinder_upgrade_partition_lib.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

LIB="$PROJECT_ROOT/tests/e2e-chaos/cinder-upgrade-db-partition/probe-lib.sh"

# The line hold_phase prints when it sees the pod, and the start of each line
# that reports a Job the partition did not stop.
POD_SEEN="OK: upgradePhase=Expanding, cinder-upg-part-db-expand runs pod expand-x7k2p"
FINISHED="FAIL: the db-expand Job finished while its partition should hold"

# A Cinder that stays in phase Expanding, with a Running pod of the expand Job
# and no success of it.
setup() {
  stub_on sleep '*'
  stub_clock 100
  stub_on kubectl 'get cinder cinder-upg-part -n openstack *' --out-raw 'Expanding|2026.1'
  stub_on kubectl 'get job cinder-upg-part-db-expand -n openstack *'
  stub_on kubectl 'get pods -n openstack -l job-name=cinder-upg-part-db-expand --field-selector=status.phase=Running *' \
    --out-raw expand-x7k2p
}

# run_lib <shell code>
# Runs the code with the library sourced under set -euo pipefail, the way the
# scripts of the suite source it.
run_lib() {
  run --separate-stderr with_stubs env NAMESPACE=openstack bash -c "set -euo pipefail; . '$LIB'; $1"
}

# --- (a) phase_rank ---
@test "phase_rank ranks the four phases in their order and any other as 0" {
  run_lib 'for phase in Expanding Migrating RollingUpdate Contracting "" Rolling; do
    echo "[$phase] $(phase_rank "$phase")"
  done'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it prints one rank per phase" \
    "[Expanding] 1
[Migrating] 2
[RollingUpdate] 3
[Contracting] 4
[] 0
[Rolling] 0" "$output"
}

# --- (b) a phase that holds ---
@test "hold_phase waits for the phase and its pod and passes when the phase holds" {
  local state='get cinder cinder-upg-part -n openstack -o jsonpath={.status.upgradePhase}|{.status.installedRelease}'
  local job='get job cinder-upg-part-db-expand -n openstack -o jsonpath={.status.succeeded}'
  local pods='get pods -n openstack -l job-name=cinder-upg-part-db-expand --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}'
  # The first round is before the operator saw the patch: no phase and no Job.
  # In the second, the list of the pods fails, which counts as no pod.
  stub_on kubectl 'get cinder *' --out-raw '|2026.1' --times 1
  stub_on kubectl 'get job *' --rc 1 --err 'the stub has no such Job' --times 1
  stub_on kubectl 'get pods *' --rc 1 --err 'the stub refuses the list' --times 1
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it reports the pod, then the hold" \
    "$POD_SEEN
EXPAND-HELD-OK: upgradePhase stayed Expanding and cinder-upg-part-db-expand did not succeed for 90s" \
    "$output"
  assert_eq "it waited once for the phase and once for the pod" "2
2" "$(stub_calls sleep)"
  # Two rounds of waiting, one that saw the pod, and one during the hold.
  assert_eq "it reads the phase and the Job in all four, and the pods in the phase before the hold" \
    "$state
$job
$state
$job
$pods
$state
$job
$pods
$state
$job" "$(stub_calls kubectl)"
}

@test "hold_phase reads the phase every 5 seconds until 90 seconds have passed" {
  # The rounds of the hold end 40, 80 and 120 seconds after its start.
  stub_clock 40
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it waits after the first two rounds" "5
5" "$(stub_calls sleep)"
  assert_eq "it reads the phase once before the hold and in its three rounds" 4 \
    "$(stub_calls kubectl | grep -c '^get cinder ')"
}

@test "hold_phase reports a contract phase that holds as CONTRACT-HELD-OK" {
  stub_on kubectl 'get cinder *' --out-raw 'Contracting|2026.1'
  # A count of 0 is no success either.
  stub_on kubectl 'get job cinder-upg-part-db-contract -n openstack *' --out-raw 0
  stub_on kubectl 'get pods -n openstack -l job-name=cinder-upg-part-db-contract --field-selector=status.phase=Running *' \
    --out-raw contract-9qd4w
  run_lib 'hold_phase contract Contracting 300'
  assert_eq "it returns 0" 0 "$status"
  assert_eq "it reports the pod, then the hold" \
    "OK: upgradePhase=Contracting, cinder-upg-part-db-contract runs pod contract-9qd4w
CONTRACT-HELD-OK: upgradePhase stayed Contracting and cinder-upg-part-db-contract did not succeed for 90s" \
    "$output"
}

# --- (c) a Job that succeeded early ---
@test "hold_phase returns 1 when the Job succeeded before a Running pod was seen" {
  stub_on kubectl 'get job cinder-upg-part-db-expand -n openstack *' --out-raw 1
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the success" "$FINISHED (succeeded=1 before a Running pod was seen)" "$output"
}

# --- (d) a phase past the wanted one ---
@test "hold_phase returns 1 on a phase past the wanted one" {
  stub_on kubectl 'get cinder *' --out-raw 'Migrating|2026.1'
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the phase and the release" \
    "$FINISHED (upgradePhase='Migrating' installedRelease=2026.1 before a Running pod was seen)" "$output"
}

@test "hold_phase returns 1 on an upgrade that already finished" {
  stub_on kubectl 'get cinder *' --out-raw '|2026.2'
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the empty phase and the new release" \
    "$FINISHED (upgradePhase='' installedRelease=2026.2 before a Running pod was seen)" "$output"
}

# --- (e) no Running pod ---
@test "hold_phase with limit 0 returns 1 without a Running pod and lists the pods" {
  stub_on kubectl 'get pods *--field-selector=status.phase=Running *'
  stub_on kubectl 'get pods -n openstack -l job-name=cinder-upg-part-db-expand -o wide' \
    --out 'expand-x7k2p   0/1   Pending'
  run_lib 'hold_phase expand Expanding 0'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the Job, the phase and the limit, then lists the pods" \
    "FAIL: no Running pod of cinder-upg-part-db-expand with upgradePhase Expanding within 0s (upgradePhase='Expanding' installedRelease=2026.1)
expand-x7k2p   0/1   Pending" "$output"
  assert_eq "it does not wait" "" "$(stub_calls sleep)"
}

# --- (f) a failed first read, and the three ends of a hold ---
@test "hold_phase returns 1 when the first read fails" {
  stub_on kubectl 'get cinder *' --rc 1 --err 'the stub refuses the read'
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it says what it waited for" \
    "FAIL: reading cinder/cinder-upg-part failed while waiting for Expanding" "$output"
}

@test "hold_phase returns 1 when the phase moves during the hold" {
  stub_on kubectl 'get cinder *' --out-raw 'Migrating|2026.1'
  stub_on kubectl 'get cinder *' --out-raw 'Expanding|2026.1' --times 1
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the new phase after the pod" \
    "$POD_SEEN
$FINISHED (upgradePhase moved to 'Migrating' during the hold)" "$output"
}

@test "hold_phase returns 1 when a read fails during the hold" {
  stub_on kubectl 'get cinder *' --rc 1 --err 'the stub refuses the read'
  stub_on kubectl 'get cinder *' --out-raw 'Expanding|2026.1' --times 1
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the hold after the pod" \
    "$POD_SEEN
FAIL: reading cinder/cinder-upg-part failed during the expand hold" "$output"
}

@test "hold_phase returns 1 when the Job succeeds during the hold" {
  stub_on kubectl 'get job cinder-upg-part-db-expand -n openstack *' --out-raw 1
  stub_on kubectl 'get job cinder-upg-part-db-expand -n openstack *' --times 1
  run_lib 'hold_phase expand Expanding 300'
  assert_eq "it returns 1" 1 "$status"
  assert_eq "it names the success after the pod" \
    "$POD_SEEN
$FINISHED (succeeded=1 during the hold)" "$output"
}
