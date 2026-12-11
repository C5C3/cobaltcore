#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-kolla-record.sh, which renders the record of the
# brownfield Kolla leg (#1951) from the measurement files in KOLLA_OUT:
#   - the eight headings come in their order;
#   - timings.tsv and disk.tsv count the last row of each name;
#   - Load renders load.tsv as a Stream | ok | failed table, and Residue the
#     final audit alone;
#   - the files of the spike's probes and its interruption are not read;
#   - a missing file renders as `not measured` and the script still exits 0,
#     for one file and for an empty directory;
#   - a `|` in a cell is escaped, an argument exits 2.
#
# The script reads files only. Each test writes its fixture into KOLLA_OUT
# under $BATS_TEST_TMPDIR.
#
# Usage: bin/bats tests/unit/hack/ci_kolla_record.bats

load '../../lib/bats/common'

RECORD_SH="$PROJECT_ROOT/hack/ci-kolla-record.sh"

HEADINGS='## Environment
## Timings
## Disk
## Images and volumes
## Memory
## Reachability
## Load
## Residue'

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_full_fixture
# Every measurement file of a run that deployed, ran the suite and left no
# residue.
write_full_fixture() {
  printf '%s\n' runner=runner-01 'os_release=Ubuntu 24.04.3 LTS' \
    kolla_ansible_ref=6b50dc55ab9667d0297f07b2f18c2a88a877f146 \
    base_image=ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391 \
    >"$KOLLA_OUT/env.txt"
  printf 'prepare-target\t12\ninstall-kolla-ansible\t95\nprechecks\t40\npull\t300\ndeploy\t600\npost-deploy\t10\nsuite\t1200\nsweep\t30\n' \
    >"$KOLLA_OUT/timings.tsv"
  printf 'start\t10485760\t52428800\nafter-pull\t15728640\t47185920\nafter-deploy\t16777216\t46137344\nafter-sweep\t10485760\t52428800\n' \
    >"$KOLLA_OUT/disk.tsv"
  printf 'quay.io/openstack.kolla/keystone\t2026.1-ubuntu-noble\tsha256:aaa\t1.2GB\n' >"$KOLLA_OUT/images.tsv"
  printf 'mariadb\t300MB\n' >"$KOLLA_OUT/volumes.tsv"
  printf 'keystone\t200MiB / 7.7GiB\t0.5%%\n' >"$KOLLA_OUT/memory.tsv"
  printf 'keystone\nmariadb\n' >"$KOLLA_OUT/containers.txt"
  printf 'pod\tkeystone-version\thttp://198.18.0.250:5000/v3\tok\t200\npod\tmariadb\t198.18.0.10:3306\tok\tgreeting\ntarget\tnodeport\thttp://198.18.0.3:30080/\tok\t200\n' \
    >"$KOLLA_OUT/reach.tsv"
  printf 'password\t1500\t0\nappcred\t1500\t0\nvalidate\t1499\t0\n' >"$KOLLA_OUT/load.tsv"
  printf 'note: module ip_vs is loaded\naudit: no residue\n' >"$KOLLA_OUT/audit-final.txt"
}

# record_section <heading>
# Prints the lines of record.md under the H2 heading, blank lines left out.
record_section() {
  awk -v heading="## $1" '
    /^## / { inside = ($0 == heading); next }
    inside && NF > 0' "$KOLLA_OUT/record.md"
}

setup() {
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  mkdir -p "$KOLLA_OUT"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a full run renders the eight headings in order" {
  write_full_fixture
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_not_contains "no warning" "$output" "::warning::"
  assert_eq "the title" "# Brownfield Kolla record" "$(head -n 1 "$KOLLA_OUT/record.md")"
  assert_eq "the headings" "$HEADINGS" "$(grep '^## ' "$KOLLA_OUT/record.md")"
  assert_not_contains "no section is unmeasured" "$(cat "$KOLLA_OUT/record.md")" "not measured"
}

@test "Load renders load.tsv as a Stream | ok | failed table" {
  printf 'password\t1500\t0\nappcred\t1490\t10\nvalidate\t1499\t0\n' >"$KOLLA_OUT/load.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_eq "the Load section" '| Stream | ok | failed |
| --- | --- | --- |
| password | 1500 | 0 |
| appcred | 1490 | 10 |
| validate | 1499 | 0 |' "$(record_section Load)"
}

@test "Residue renders the final audit" {
  printf 'note: module ip_vs is loaded\naudit: no residue\n' >"$KOLLA_OUT/audit-final.txt"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_eq "the Residue section" 'Audit of the runner (`audit-final.txt`):
```text
note: module ip_vs is loaded
audit: no residue
```' "$(record_section Residue)"
}

@test "the record reads none of the spike's files" {
  printf 'interrupted at mariadb after 412s\n' >"$KOLLA_OUT/interrupt.txt"
  printf 'rabbitmq_left_out=yes\n' >"$KOLLA_OUT/rabbitmq.txt"
  printf 'Service\tmanaged-delete\tyes\tabsent\tabsent\tmatch\n' >"$KOLLA_OUT/korc.tsv"
  printf 'residue: container brownfield-kolla-host\naudit: 1 residue\n' >"$KOLLA_OUT/audit-interrupted.txt"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  local record
  record="$(cat "$KOLLA_OUT/record.md")"
  assert_not_contains "no interruption" "$record" "interrupted at"
  assert_not_contains "no RabbitMQ" "$record" "rabbitmq_left_out"
  assert_not_contains "no K-ORC" "$record" "managed-delete"
  assert_not_contains "no audit after an interruption" "$record" "residue: container"
  assert_eq "without audit-final.txt the Residue section reads not measured" "not measured" \
    "$(record_section Residue)"
}

@test "timings and disk count the last row of each name" {
  printf 'sweep\t20\nprepare-target\t12\ndeploy\t100\nsweep\t25\npost-deploy\t3\nsuite\t1234\nsweep\t30\n' >"$KOLLA_OUT/timings.tsv"
  printf 'after-sweep\t1048576\t1048576\nstart\t1048576\t9437184\nafter-deploy\t3145728\t7340032\nafter-sweep\t2097152\t8388608\n' \
    >"$KOLLA_OUT/disk.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_eq "the timings table" '| Phase | Seconds |
| --- | --- |
| sweep | 30 |
| prepare-target | 12 |
| deploy | 100 |
| post-deploy | 3 |
| suite | 1234 |' "$(record_section Timings)"
  soft assert_eq "the disk table" '| Point | Used GiB | Free GiB |
| --- | --- | --- |
| after-sweep | 2.0 | 8.0 |
| start | 1.0 | 9.0 |
| after-deploy | 3.0 | 7.0 |' "$(record_section Disk)"
}

@test "a missing load.tsv renders not measured under Load and exits 0" {
  write_full_fixture
  rm "$KOLLA_OUT/load.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_not_contains "no warning" "$output" "::warning::"
  soft assert_eq "the Load section" "not measured" "$(record_section Load)"
  soft assert_eq "that section only" 1 "$(grep -c 'not measured' "$KOLLA_OUT/record.md")"
}

@test "an empty directory renders not measured everywhere and exits 0" {
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_not_contains "no warning" "$output" "::warning::"
  assert_eq "the headings" "$HEADINGS" "$(grep '^## ' "$KOLLA_OUT/record.md")"
  local heading
  while IFS= read -r heading; do
    soft assert_eq "the section ${heading#\#\# }" "not measured" "$(record_section "${heading#\#\# }")"
  done <<<"$(grep '^## ' "$KOLLA_OUT/record.md")"
}

@test "a measurement that found nothing renders a table without rows" {
  # hack/ci-kolla-deploy.sh writes an empty file when a list is empty.
  : >"$KOLLA_OUT/memory.tsv"
  : >"$KOLLA_OUT/containers.txt"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_eq "the Memory section" 'Containers that run after deploy: none.
| Container | Memory | CPU |
| --- | --- | --- |' "$(record_section Memory)"
}

@test "a pipe in a cell is escaped" {
  printf 'pod\tkeystone-version\thttp://v/v3\tfail\tURLError: a|b\n' >"$KOLLA_OUT/reach.tsv"
  printf 'note=a|b\n' >"$KOLLA_OUT/env.txt"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_contains "reach.tsv" "$(record_section Reachability)" '| pod | keystone-version | http://v/v3 | fail | URLError: a\|b |'
  soft assert_contains "env.txt" "$(record_section Environment)" '| note | a\|b |'
}

@test "KOLLA_OUT defaults to _output/brownfield-kolla" {
  unset KOLLA_OUT
  mkdir -p "$BATS_TEST_TMPDIR/cwd"
  cd "$BATS_TEST_TMPDIR/cwd"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_eq "the record" "# Brownfield Kolla record" \
    "$(head -n 1 "$BATS_TEST_TMPDIR/cwd/_output/brownfield-kolla/record.md")"
}

@test "an argument exits 2 without a record" {
  local arg
  for arg in container host extra; do
    run "$RECORD_SH" "$arg"
    soft assert_eq "$arg: exit status" 2 "$status"
    soft assert_contains "$arg: message" "$output" "no argument expected, got '$arg'"
  done
  soft assert_eq "no record" "" "$(ls -A "$KOLLA_OUT")"
}
