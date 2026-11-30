#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-nova-libvirt/guest-dataplane/guest-user-data.sh, the
# user-data whose probe lines the guest data plane suite reads:
#   - a booted guest writes its address, its instance ID, and an ok for the
#     first ping to the peer
#   - without a lease and without an answer of the metadata service it writes
#     none and error, and a peer that does not answer is lost
#   - it waits 300 s for /dev/vdb, then runs both probe loops side by side, and
#     a volume that is no block device is an error, with nothing written to it
#   - kernel messages go off the console before anything else runs, and an
#     HTTP error of the metadata service counts as no answer
#
# Each test renders the script with the sed command of the suite, runs it with
# sh, and moves the serial console, /dev/vdb and the drop_caches file under
# its temporary directory. The commands of the guest are fakes, as are date
# and sleep. The two probe loops never end by themselves, so the fake sleep
# kills its parent, the loop, when it is called for their pause of 2 s.
#
# A test has no block device, so the ok line of the disk probe is left out.
#
# Usage: bin/bats tests/unit/ci/nova_libvirt_guest_user_data.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

USER_DATA=tests/e2e-nova-libvirt/guest-dataplane/guest-user-data.sh
PEER_IP=10.241.0.9

# A guest with a lease, an instance ID and a peer that answers. It finds no
# block device, so it waits for the volume to the end.
setup() {
  TTY="$BATS_TEST_TMPDIR/ttyS0"
  VDB="$BATS_TEST_TMPDIR/vdb"
  DROP_CACHES="$BATS_TEST_TMPDIR/drop_caches"
  stub_on dmesg '*'
  stub_on date '-u +%T' --out 10:00:00
  stub_on ip '-4 addr show eth0' --out '2: eth0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1442 qlen 1000
    inet 10.241.0.5/24 brd 10.241.0.255 scope global eth0'
  stub_on curl '*' --out-raw i-0000002a
  stub_on ping '*'
  # Only the wait for the volume calls sleep 1. Any other pause ends its loop,
  # so a script with a changed pause fails a test instead of hanging it.
  stub_script sleep <<'EOF'
[ "$1" = 1 ] || kill "$PPID"
EOF
}

# stop_at_the_volume: ends the guest at its first wait for the volume, for a
# test that needs no probe loop, because 300 calls of a fake take 0.3 s.
stop_at_the_volume() {
  stub_script sleep <<'EOF'
kill "$PPID"
EOF
}

# run_guest: render the user-data and run it. Its lines are appended, because a
# serial console keeps every line. The script writes to all three paths, so
# none of the real ones may be left.
run_guest() {
  local script="$BATS_TEST_TMPDIR/user-data.sh"
  sed "s|@PEER@|$PEER_IP|" "$PROJECT_ROOT/$USER_DATA" |
    sed -e "s|>/dev/ttyS0|>>$TTY|" -e "s|/dev/vdb|$VDB|g" \
      -e "s|/proc/sys/vm/drop_caches|$DROP_CACHES|" >"$script"
  assert_eq "the rendered script names only the moved paths" "$DROP_CACHES $TTY $VDB" \
    "$(grep -oE '/[^ ]*/(ttyS0|vdb|drop_caches)' "$script" | LC_ALL=C sort -u | paste -sd ' ' -)"
  run with_stubs sh "$script"
  mark_executed "$USER_DATA"
}

# console <kind>: the lines of one kind of probe.
console() {
  grep "^guest-probe $1 " "$TTY"
}

@test "a booted guest writes its dhcp, metadata and net lines" {
  run_guest
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the dhcp line carries the address, the metadata line the instance ID" \
    'guest-probe dhcp 1 10:00:00 ok 10.241.0.5
guest-probe metadata 1 10:00:00 ok i-0000002a' "$(sed -n 1,2p "$TTY")"
  assert_eq "the net line says ok" 'guest-probe net 1 10:00:00 ok' "$(console net)"
  assert_eq "it pings the peer once, for at most a second" "-c 1 -W 1 $PEER_IP" "$(stub_calls ping)"
}

@test "a guest without a lease and without metadata writes none and error" {
  stub_on ip '-4 addr show eth0' --out '2: eth0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1442 qlen 1000'
  stub_on curl '*' --rc 22
  stop_at_the_volume
  run_guest
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the dhcp line says none, the metadata line error" \
    'guest-probe dhcp 1 10:00:00 none
guest-probe metadata 1 10:00:00 error' "$(cat "$TTY")"
}

@test "a peer that does not answer is lost" {
  stub_on ping '*' --rc 1
  run_guest
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the net line says lost" 'guest-probe net 1 10:00:00 lost' "$(console net)"
  assert_eq "it pinged the peer" "-c 1 -W 1 $PEER_IP" "$(stub_calls ping)"
}

# A disk probe that took the plain file for the volume would read its own
# write back and say ok.
@test "a volume that is no block device is an error after 300 waits of 1 s" {
  : >"$VDB"
  run_guest
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "the disk line says error" 'guest-probe disk 1 10:00:00 error 1' "$(console disk)"
  assert_eq "300 waits come before the pauses of the two loops" '300 times sleep 1
2 times sleep 2' "$(stub_calls sleep | uniq -c | awk '{ print $1 " times sleep " $2 }')"
  assert_eq "nothing is written to the file" "" "$(cat "$VDB")"
  assert_file_not_exists "$DROP_CACHES"
  # A net loop in the foreground would hold up the disk loop for good, but the
  # fake sleep ends it. The shell then reports that a command was terminated.
  assert_eq "no loop runs in the foreground" "" "$output"
}

@test "kernel messages go off the console first, and curl fails on an HTTP error" {
  stop_at_the_volume
  run_guest
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "dmesg -n 1 is the first call" "dmesg -n 1" "$(stub_calls | sed -n 1p)"
  assert_eq "curl asks for the instance ID, for at most 10 s" \
    "-sf -m 10 http://169.254.169.254/latest/meta-data/instance-id" "$(stub_calls curl)"
}
