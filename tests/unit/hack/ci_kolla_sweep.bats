#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-kolla-sweep.sh, which removes what the brownfield Kolla test
# bed (#1951) left on a runner without any state from the job that left it,
# and whose --audit lists it:
#   - a clean runner gets no removing call;
#   - the labelled container, volume and network go in that order, the kind
#     node disconnected first, then the target's image, and nothing the test
#     bed did not label;
#   - the working directories go, once when KOLLA_WORK is /tmp/brownfield-kolla;
#   - a container docker cannot remove, a docker that cannot list, in a sweep
#     and in --audit, and a missing docker fail with an annotation;
#   - --audit lists one residue line per leftover, changes nothing, and
#     reports a loaded ip_vs as a note only;
#   - no call needs root: sudo, ip, systemctl, sysctl and modprobe are
#     tripwires.
#
# No test reaches a Docker daemon or the host's /etc: docker is a fake whose
# objects live in files under $STUB_DIR/state, and every host path sits under
# KOLLA_HOST_ROOT.
#
# Usage: bin/bats tests/unit/hack/ci_kolla_sweep.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SWEEP_SH="$PROJECT_ROOT/hack/ci-kolla-sweep.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_docker_fake
# A docker whose objects are lines of files under $STUB_DIR/state:
# containers, volumes and networks as "<name> <label>...", attached as
# "<network> <container>", images as "<repository>:<tag> <id>". With
# state/rm-sticky, `docker rm` exits 0 and removes nothing.
write_docker_fake() {
  stub_script docker <<'STUB'
S="$STUB_DIR/state"
for f in containers volumes networks attached images; do
  [ -f "$S/$f" ] || : >"$S/$f"
done
filter=
prev=
last=
for a in "$@"; do
  if [ "$prev" = --filter ]; then filter="${a#label=}"; fi
  prev="$a"
  last="$a"
done
labelled() {
  while read -r name labels; do
    [ -n "$name" ] || continue
    case " $labels " in
      *" $filter "* | *" $filter="*) echo "$name" ;;
    esac
  done <"$1"
}
drop() {
  grep -v -e "^$2\$" -e "^$2 " "$1" >"$1.new" || true
  mv "$1.new" "$1"
}
case "$1 $2" in
  "info --format") echo /var/lib/docker ;;
  "ps -a") labelled "$S/containers" ;;
  "volume ls") labelled "$S/volumes" ;;
  "network ls") labelled "$S/networks" ;;
  "network inspect")
    while read -r net name; do
      [ "$net" != "$last" ] || echo "$name"
    done <"$S/attached"
    ;;
  "network disconnect")
    grep -vx "$4 $5" "$S/attached" >"$S/attached.new" || true
    mv "$S/attached.new" "$S/attached"
    ;;
  "network rm")
    shift 2
    for n in "$@"; do drop "$S/networks" "$n"; drop "$S/attached" "$n"; done
    ;;
  "volume rm")
    shift 2
    for n in "$@"; do drop "$S/volumes" "$n"; done
    ;;
  "rm -f")
    [ ! -f "$S/rm-sticky" ] || exit 0
    shift 3
    for n in "$@"; do
      drop "$S/containers" "$n"
      grep -v " $n\$" "$S/attached" >"$S/attached.new" || true
      mv "$S/attached.new" "$S/attached"
    done
    ;;
  "image ls") cat "$S/images" ;;
  "image rm")
    shift 2
    [ "$1" != -f ] || shift
    for n in "$@"; do
      grep -v -e " $n\$" -e "^$n " "$S/images" >"$S/images.new" || true
      mv "$S/images.new" "$S/images"
    done
    ;;
  *)
    echo "docker fake: unexpected call: $*" >&2
    exit 64
    ;;
esac
STUB
}

# write_rm_fake
# rm logs its call and removes the test's own files.
write_rm_fake() {
  stub_script rm <<'STUB'
exec /bin/rm "$@"
STUB
}

setup() {
  ROOT="$BATS_TEST_TMPDIR/root"
  mkdir -p "$ROOT/proc"
  : >"$ROOT/proc/modules"
  export KOLLA_HOST_ROOT="$ROOT"
  export KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  unset KOLLA_OUT KOLLA_AUDIT_FILE
  local cmd
  for cmd in kubectl apt-get python3 curl sudo ip systemctl sysctl modprobe dpkg-query; do
    stub_on "$cmd" '*' --rc 97 --err "tripwire: $cmd"
  done
  write_docker_fake
  write_rm_fake
  stub_on sleep '*'
  stub_on df '-Pk /var/lib/docker' --out 'Filesystem 1024-blocks Used Available Capacity Mounted on
/dev/sda1 200000 150000 50000 75% /'
}

# state <file> <line>... — Write the lines into a state file of the fakes.
state() {
  local f="$STUB_DIR/state/$1"
  shift
  printf '%s\n' "$@" >"$f"
}

# state_of <file> — Print a state file of the fakes.
state_of() {
  cat "$STUB_DIR/state/$1" 2>/dev/null || true
}

# call_line <extended regular expression> — The line number of the first
# call in calls.log that matches, empty when none does.
call_line() {
  grep -nE -- "$1" "$STUB_DIR/calls.log" | sed -n '1s/:.*//p'
}

# removing_calls — The calls that remove or change something.
removing_calls() {
  stub_calls_matching '^(docker (rm|volume rm|network rm|network disconnect|image rm)|rm )'
}

# kolla_leftovers — One leftover of every kind the test bed makes.
kolla_leftovers() {
  state containers "brownfield-kolla-host cobaltcore.brownfield-kolla=true"
  state volumes "brownfield-kolla-docker cobaltcore.brownfield-kolla=true"
  state networks "brownfield-kolla cobaltcore.brownfield-kolla=true"
  state images "cobaltcore/brownfield-kolla-host:local sha256:aaa"
  mkdir -p "$KOLLA_WORK" "$ROOT/tmp/brownfield-kolla"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a clean runner gets no removing call" {
  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 0" "0" "$status"
  assert_eq "nothing is removed" "" "$(removing_calls)"
  assert_contains "the audit finds nothing" "$output" "audit: no residue"
}

@test "the test bed's objects go in order, the kind node disconnected first" {
  local disconnect rm vol net
  state containers "brownfield-kolla-host cobaltcore.brownfield-kolla=true" \
    "cobaltcore-control-plane io.x-k8s.kind.cluster=cobaltcore"
  state volumes "brownfield-kolla-docker cobaltcore.brownfield-kolla=true"
  state networks "brownfield-kolla cobaltcore.brownfield-kolla=true" "kind"
  state attached "brownfield-kolla brownfield-kolla-host" "brownfield-kolla cobaltcore-control-plane"
  state images "cobaltcore/brownfield-kolla-host:local sha256:aaa" "ubuntu:24.04 sha256:ccc"

  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 0" "0" "$status"
  disconnect="$(call_line '^docker network disconnect -f brownfield-kolla cobaltcore-control-plane$')"
  rm="$(call_line '^docker rm -f -v brownfield-kolla-host$')"
  vol="$(call_line '^docker volume rm brownfield-kolla-docker$')"
  net="$(call_line '^docker network rm brownfield-kolla$')"
  assert_before "the kind node is disconnected before the container goes" "$disconnect" "$rm"
  assert_before "the container goes before the volume" "$rm" "$vol"
  assert_before "the volume goes before the network" "$vol" "$net"
  assert_eq "the labelled container itself is not disconnected" "" \
    "$(stub_calls_matching '^docker network disconnect .* brownfield-kolla-host$')"
  assert_contains "the target image goes" "$(stub_calls docker)" "image rm cobaltcore/brownfield-kolla-host:local"
  assert_eq "the kind node stays" "cobaltcore-control-plane io.x-k8s.kind.cluster=cobaltcore" "$(state_of containers)"
  assert_eq "the base image stays" "ubuntu:24.04 sha256:ccc" "$(state_of images)"
  assert_contains "the audit finds nothing" "$output" "audit: no residue"
}

@test "what the test bed did not label stays on the runner" {
  state containers "mariadb kolla_version=2026.1"
  state volumes "mariadb kolla_managed=true"
  state images "quay.io/openstack.kolla/keystone:2026.1-ubuntu-noble sha256:bbb"
  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 0" "0" "$status"
  assert_eq "nothing is removed" "" "$(removing_calls)"
  assert_eq "the container stays" "mariadb kolla_version=2026.1" "$(state_of containers)"
  assert_eq "the volume stays" "mariadb kolla_managed=true" "$(state_of volumes)"
  assert_eq "the image stays" "quay.io/openstack.kolla/keystone:2026.1-ubuntu-noble sha256:bbb" "$(state_of images)"
  assert_contains "and none of them is a residue" "$output" "audit: no residue"
}

@test "a container that docker rm leaves in place is a residue, after three attempts" {
  state containers "brownfield-kolla-host cobaltcore.brownfield-kolla=true"
  : >"$STUB_DIR/state/rm-sticky"
  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 1" "1" "$status"
  assert_contains "the audit names the container" "$output" "residue: container brownfield-kolla-host"
  assert_eq "docker rm is tried three times" "3" "$(stub_calls_matching '^docker rm -f -v brownfield-kolla-host$' | grep -c .)"
  assert_eq "five seconds apart" "5
5" "$(stub_calls sleep)"
}

@test "a docker that cannot list exits 1 with an annotation" {
  stub_script docker <<'STUB'
echo "Cannot connect to the Docker daemon" >&2
exit 1
STUB
  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation says so" "$output" "failed; the runner cannot be checked"
  assert_contains "from the first docker list" "$output" "::error::hack/ci-kolla-sweep.sh: docker network ls"
  assert_not_contains "it never reports a clean runner" "$output" "audit: no residue"
}

@test "--audit with a docker that cannot list exits 1 and reports no clean runner" {
  stub_script docker <<'STUB'
echo "Cannot connect to the Docker daemon" >&2
exit 1
STUB
  export KOLLA_AUDIT_FILE="$BATS_TEST_TMPDIR/out/audit.txt"
  run with_stubs bash "$SWEEP_SH" --audit
  assert_eq "exits 1" "1" "$status"
  assert_contains "an annotation names the docker list" "$output" "::error::hack/ci-kolla-sweep.sh: docker ps -a"
  assert_not_contains "it never reports a clean runner" "$output" "audit: no residue"
  assert_file_not_exists "$KOLLA_AUDIT_FILE"
}

@test "the working directories go, once when KOLLA_WORK is /tmp/brownfield-kolla" {
  mkdir -p "$KOLLA_WORK" "$ROOT/tmp/brownfield-kolla"
  printf 'KOLLA_ADMIN_PASSWORD=x\n' >"$KOLLA_WORK/target.env"
  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 0" "0" "$status"
  assert_file_not_exists "$KOLLA_WORK"
  assert_file_not_exists "$ROOT/tmp/brownfield-kolla"

  stub_calls_clear
  mkdir -p "$ROOT/tmp/brownfield-kolla"
  KOLLA_WORK="$ROOT/tmp/brownfield-kolla" run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 0 again" "0" "$status"
  assert_file_not_exists "$ROOT/tmp/brownfield-kolla"
  assert_eq "one removal" "rm -rf $ROOT/tmp/brownfield-kolla" "$(stub_calls_matching '^rm -rf ')"
}

@test "without docker on PATH it exits 2 with an annotation" {
  mkdir -p "$BATS_TEST_TMPDIR/empty"
  run env PATH="$BATS_TEST_TMPDIR/empty" /bin/bash "$SWEEP_SH"
  assert_eq "exits 2" "2" "$status"
  assert_eq "an annotation names docker" "::error::hack/ci-kolla-sweep.sh: docker is not on PATH" "$output"
}

@test "an unknown argument exits 2" {
  run with_stubs bash "$SWEEP_SH" --force
  assert_eq "exits 2" "2" "$status"
  assert_contains "an annotation names the usage" "$output" "usage: hack/ci-kolla-sweep.sh [--audit]"
  assert_eq "docker is never called" "" "$(stub_calls docker)"
}

@test "--audit lists one residue line per leftover, exits 1 and removes nothing" {
  kolla_leftovers
  run with_stubs bash "$SWEEP_SH" --audit
  assert_eq "exits 1" "1" "$status"
  assert_eq "one residue line per leftover" "residue: container brownfield-kolla-host
residue: volume brownfield-kolla-docker
residue: network brownfield-kolla
residue: directory /tmp/brownfield-kolla
residue: directory $KOLLA_WORK
residue: image cobaltcore/brownfield-kolla-host:local" "$(grep '^residue:' <<<"$output")"
  assert_contains "and a count" "$output" "audit: 6 residue"
  assert_eq "nothing is removed" "" "$(removing_calls)"
}

@test "a sweep removes every leftover --audit lists" {
  kolla_leftovers
  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 0" "0" "$status"
  assert_contains "the audit after it finds nothing" "$output" "audit: no residue"
}

@test "--audit on a clean runner exits 0" {
  run with_stubs bash "$SWEEP_SH" --audit
  assert_eq "exits 0" "0" "$status"
  assert_eq "it says so" "audit: no residue" "$output"
}

@test "--audit notes a loaded ip_vs and still exits 0" {
  printf 'ip_vs 200704 0 - Live 0x0000000000000000\nnf_conntrack 1 1 ip_vs, Live 0x0\n' >"$ROOT/proc/modules"
  run with_stubs bash "$SWEEP_SH" --audit
  assert_eq "exits 0" "0" "$status"
  assert_eq "a note for the module" "note: module ip_vs is loaded
audit: no residue" "$output"
}

@test "with KOLLA_OUT and KOLLA_AUDIT_FILE it appends its measurements and writes the audit" {
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  export KOLLA_AUDIT_FILE="$KOLLA_OUT/audit-final.txt"
  mkdir -p "$KOLLA_OUT"
  printf 'sweep\t3\n' >"$KOLLA_OUT/timings.tsv"
  state containers "brownfield-kolla-host cobaltcore.brownfield-kolla=true"
  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 0" "0" "$status"
  assert_eq "the first sweep row stays and a second follows" "2" "$(grep -c '^sweep	[0-9][0-9]*$' "$KOLLA_OUT/timings.tsv")"
  assert_eq "the disk row after the sweep" "after-sweep	150000	50000" "$(cat "$KOLLA_OUT/disk.tsv")"
  assert_eq "the audit file holds the audit" "audit: no residue" "$(cat "$KOLLA_AUDIT_FILE")"
}

@test "a measurement docker cannot make is a warning, not a failure" {
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  stub_on df '*' --rc 1 --err 'df: /var/lib/docker: No such file or directory'
  run with_stubs bash "$SWEEP_SH"
  assert_eq "exits 0" "0" "$status"
  assert_contains "a warning says so" "$output" "::warning::hack/ci-kolla-sweep.sh: the disk use"
  assert_file_not_exists "$KOLLA_OUT/disk.tsv"
}
