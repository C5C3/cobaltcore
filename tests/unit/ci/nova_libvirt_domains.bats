#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-nova-libvirt/server-boot/libvirt-domains.sh, which removes
# every libvirt domain through the libvirt-e2e pods:
#   - it destroys each running domain, undefines each domain, and reports a
#     pod that then lists none
#   - a domain the last list still holds, and a libvirt that does not answer
#     that list, exit 1 with a line of their own
#   - a destroy, an undefine or the wait for the pods may fail: the last list
#     decides alone
#   - a failed pod listing exits 1 without a line, and no pod exits 0
#   - one pod that is not clean, or does not answer, fails the run after both
#     pods were handled
#
# kubectl is a fake that answers the virsh calls it would run in the pods. No
# libvirt is involved.
#
# Usage: bin/bats tests/unit/ci/nova_libvirt_domains.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e-nova-libvirt/server-boot/libvirt-domains.sh"
POD_A=pod/libvirt-e2e-a
POD_B=pod/libvirt-e2e-b
WAIT='wait pod -n nova-e2e -l app.kubernetes.io/name=libvirt-e2e --for=condition=Ready --timeout=120s'
LIST_PODS='get pod -n nova-e2e -o name -l app.kubernetes.io/name=libvirt-e2e'
VIRSH='-c libvirtd -- virsh -c qemu:///system'

# One pod, whose libvirt runs instance-1 and instance-2 and also knows the
# shut-off instance-3. Its last list is empty. virsh ends each list with a
# blank line.
setup() {
  stub_on kubectl "$WAIT"
  stub_on kubectl "$LIST_PODS" --out "$POD_A"
  virsh_in "$POD_A" 'destroy *'
  virsh_in "$POD_A" 'undefine *'
  virsh_in "$POD_A" 'list --name' --out $'instance-1\ninstance-2\n'
  virsh_in "$POD_A" 'list --all --name' --out-raw $'\n'
  virsh_in "$POD_A" 'list --all --name' --out $'instance-1\ninstance-2\ninstance-3\n' --times 1
}

# virsh_in <pod> <virsh arguments> [<option>...]: what virsh in the pod answers.
virsh_in() {
  local pod="$1" args="$2"
  shift 2
  stub_on kubectl "exec -n nova-e2e $pod $VIRSH $args" "$@"
}

# virsh_calls <pod>: the arguments of each virsh call in the pod.
virsh_calls() {
  stub_calls kubectl | sed -n "s|^exec -n nova-e2e $1 $VIRSH ||p"
}

run_script() {
  run --separate-stderr with_stubs env NAMESPACE=nova-e2e bash "$SCRIPT"
}

@test "every domain is destroyed and undefined, and the pod ends clean" {
  run_script
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it reports the clean pod" "OK: libvirt in $POD_A lists no domain" "$output"
  assert_eq "it waits for the pods before it lists them" "$WAIT
$LIST_PODS" "$(stub_calls kubectl | grep -v '^exec ')"
  assert_eq "it destroys the running domains, undefines all, and lists again" 'list --name
destroy instance-1
destroy instance-2
list --all --name
undefine --managed-save --snapshots-metadata --nvram instance-1
undefine --managed-save --snapshots-metadata --nvram instance-2
undefine --managed-save --snapshots-metadata --nvram instance-3
list --all --name' "$(virsh_calls "$POD_A")"
}

@test "a domain that is still listed exits 1" {
  virsh_in "$POD_A" 'list --all --name' --out $'instance-1\ninstance-3\n'
  run_script
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the domains that are left" \
    "ERROR: libvirt in $POD_A still lists instance-1 instance-3 after the destroy and undefine" "$output"
}

@test "a libvirt that does not answer exits 1" {
  virsh_in "$POD_A" '*' --rc 1 --err 'error: failed to connect to the hypervisor'
  run_script
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it says that the domains are unknown" \
    "ERROR: libvirt in $POD_A does not answer, so its domains are unknown" "$output"
  assert_contains "virsh's message reaches stderr" "$stderr" 'error: failed to connect to the hypervisor'
}

# check_failed_step <pattern of the call> <number of calls>
check_failed_step() {
  stub_on kubectl "$1" --rc 1 --err 'error: the fake refuses the call'
  run_script
  assert_eq "the failed calls are made" "$2" "$(grep -c '^error: the fake refuses the call$' <<<"$stderr")"
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the empty last list decides" "OK: libvirt in $POD_A lists no domain" "$output"
}
bats_test_function --description "a failed destroy does not decide" -- check_failed_step '* destroy *' 2
bats_test_function --description "a failed undefine does not decide" -- check_failed_step '* undefine *' 3
bats_test_function --description "a failed wait for the pods does not decide" -- check_failed_step 'wait *' 1

@test "a failed pod listing exits 1 without a line" {
  stub_on kubectl "$LIST_PODS" --rc 3 --err 'Error from server: no list'
  run_script
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "kubectl's message reaches stderr" 'Error from server: no list' "$stderr"
  assert_eq "it makes no call after the failed one" "$WAIT
$LIST_PODS" "$(stub_calls kubectl)"
  assert_eq "the script prints no line" "" "$output"
}

@test "no pod exits 0" {
  stub_on kubectl "$LIST_PODS" --out ''
  run_script
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it makes no call after the empty list" "$WAIT
$LIST_PODS" "$(stub_calls kubectl)"
  assert_eq "the script prints no line" "" "$output"
}

# check_unclean_pod_of_two <report> <option>...: what the script reports for the
# first of two pods, and what virsh answers there to each list of all domains.
check_unclean_pod_of_two() {
  local report="$1"
  shift
  stub_on kubectl "$LIST_PODS" --out "$POD_A"$'\n'"$POD_B"
  virsh_in "$POD_A" 'list --all --name' "$@"
  virsh_in "$POD_B" 'list --name' --out $'instance-8\n'
  virsh_in "$POD_B" 'list --all --name' --out-raw $'\n'
  virsh_in "$POD_B" 'list --all --name' --out $'instance-8\n' --times 1
  virsh_in "$POD_B" 'destroy instance-8'
  virsh_in "$POD_B" 'undefine * instance-8'
  run_script
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it reports both pods" \
    "ERROR: libvirt in $POD_A $report
OK: libvirt in $POD_B lists no domain" "$output"
  assert_eq "it removes the domains of the second pod" 'list --name
destroy instance-8
list --all --name
undefine --managed-save --snapshots-metadata --nvram instance-8
list --all --name' "$(virsh_calls "$POD_B")"
}
bats_test_function --description "one unclean pod of two exits 1 after both were handled" -- \
  check_unclean_pod_of_two "still lists instance-1 after the destroy and undefine" --out $'instance-1\n'
bats_test_function --description "one pod of two that does not answer exits 1 after both were handled" -- \
  check_unclean_pod_of_two "does not answer, so its domains are unknown" --rc 1
