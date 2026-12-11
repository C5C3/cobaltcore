#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-kolla-record.sh, which renders the record of the
# brownfield Kolla leg (#1951) from the measurement files in KOLLA_OUT:
#   - the headings come in their order, with one Answers line per question
#     of the spike, each naming its verdict and its files;
#   - timings.tsv and disk.tsv count the last row of each name, and the
#     duration leaves the sweep out;
#   - a verdict that the files cannot settle reads unclear, a K-ORC row
#     K-ORC did not adopt never reads no, and an interrupted run that ended
#     early names its exit;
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
## Answers
## Timings
## Disk
## Images and volumes
## Memory
## Reachability
## RabbitMQ
## K-ORC
## Residue'

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_full_fixture
# Every measurement file of a run that deployed, with a residue after the
# interruption and none at the end.
write_full_fixture() {
  printf '%s\n' runner=runner-01 'os_release=Ubuntu 24.04.3 LTS' \
    kolla_ansible_ref=6b50dc55ab9667d0297f07b2f18c2a88a877f146 \
    base_image=ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391 \
    >"$KOLLA_OUT/env.txt"
  printf 'interrupted at mariadb after 412s\n' >"$KOLLA_OUT/interrupt.txt"
  printf 'prepare-target\t12\ninstall-kolla-ansible\t95\nprechecks\t40\npull\t300\ndeploy\t600\npost-deploy\t10\nsweep\t30\n' \
    >"$KOLLA_OUT/timings.tsv"
  printf 'start\t10485760\t52428800\nafter-pull\t15728640\t47185920\nafter-deploy\t16777216\t46137344\nafter-sweep\t10485760\t52428800\n' \
    >"$KOLLA_OUT/disk.tsv"
  printf 'quay.io/openstack.kolla/keystone\t2026.1-ubuntu-noble\tsha256:aaa\t1.2GB\n' >"$KOLLA_OUT/images.tsv"
  printf 'mariadb\t300MB\n' >"$KOLLA_OUT/volumes.tsv"
  printf 'keystone\t200MiB / 7.7GiB\t0.5%%\n' >"$KOLLA_OUT/memory.tsv"
  printf 'keystone\nmariadb\n' >"$KOLLA_OUT/containers.txt"
  printf 'pod\tkeystone-version\thttp://198.18.0.250:5000/v3\tok\t200\npod\tmariadb\t198.18.0.10:3306\tok\tgreeting\ntarget\tnodeport\thttp://198.18.0.3:30080/\tok\t200\ntarget\tclusterip\thttp://10.96.0.5:8080/\tfail\ttimed out\n' \
    >"$KOLLA_OUT/reach.tsv"
  printf '%s\n' rabbitmq_container=absent notification_driver=noop keystone_health=healthy \
    amqp_error_lines=0 token_issue=ok rabbitmq_left_out=yes >"$KOLLA_OUT/rabbitmq.txt"
  printf '# k-orc commit bce09a0 (deploy/bases/operators/sources/k-orc.yaml)\nService\tmanaged-delete\tyes\tabsent\tabsent\tmatch\nEndpoint\tmanaged-delete\tyes\tabsent\tabsent\tmatch\nService\tmanaged-detach\tyes\tpresent\tpresent\tmatch\n' \
    >"$KOLLA_OUT/korc.tsv"
  printf 'residue: container brownfield-kolla-host\naudit: 1 residue\n' >"$KOLLA_OUT/audit-interrupted.txt"
  printf 'note: module ip_vs is loaded\naudit: no residue\n' >"$KOLLA_OUT/audit-final.txt"
}

# record_section <heading>
# Prints the lines of record.md under the H2 heading, blank lines left out.
record_section() {
  awk -v heading="## $1" '
    /^## / { inside = ($0 == heading); next }
    inside && NF > 0' "$KOLLA_OUT/record.md"
}

# answer <question>
# Prints the Answers line of the question.
answer() {
  grep -F -- "- $1: " "$KOLLA_OUT/record.md"
}

setup() {
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  mkdir -p "$KOLLA_OUT"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a full run renders every heading in order with one answer per question" {
  write_full_fixture
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_not_contains "no warning" "$output" "::warning::"
  assert_eq "the title" "# Brownfield Kolla record" "$(head -n 1 "$KOLLA_OUT/record.md")"
  assert_eq "the headings" "$HEADINGS" "$(grep '^## ' "$KOLLA_OUT/record.md")"
  assert_eq "the Answers lines" 6 "$(record_section Answers | grep -c '^- ')"
  assert_not_contains "no section is unmeasured" "$(cat "$KOLLA_OUT/record.md")" "not measured"
}

@test "the answers carry the verdicts and their files" {
  write_full_fixture
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_eq "deploys as is" \
    '- Deploys as is: yes (`timings.tsv`, `interrupt.txt`)' \
    "$(answer 'Deploys as is')"
  assert_eq "reachability" \
    '- Pods reach Keystone and MariaDB, and the deployment reaches a Service: yes; pods: every check ok; NodePort from the target: ok; ClusterIP from the target: fail, a route would be needed (`reach.tsv`)' \
    "$(answer 'Pods reach Keystone and MariaDB, and the deployment reaches a Service')"
  assert_eq "RabbitMQ" \
    '- RabbitMQ left out: yes; notification driver noop, rabbitmq container absent (`rabbitmq.txt`)' \
    "$(answer 'RabbitMQ left out')"
  assert_eq "duration and disk" \
    '- Duration and disk: 1057 s (17.6 min) to deploy; 6.0 GiB more used after deploy than at start (`timings.tsv`, `disk.tsv`)' \
    "$(answer 'Duration and disk')"
  assert_eq "K-ORC" \
    '- K-ORC deletes an adopted row: yes; Service adopted yes, row absent, Endpoint adopted yes, row absent (`korc.tsv`)' \
    "$(answer 'K-ORC deletes an adopted row')"
  assert_eq "residue" \
    '- Nothing left behind: no; interrupted at mariadb after 412s; residue after the interruption: 1, at the end: 0 (`interrupt.txt`, `audit-interrupted.txt`, `audit-final.txt`)' \
    "$(answer 'Nothing left behind')"
}

@test "timings and disk count the last row of each name" {
  printf 'sweep\t20\nprepare-target\t12\ndeploy\t100\nsweep\t25\npost-deploy\t3\nsweep\t30\n' >"$KOLLA_OUT/timings.tsv"
  printf 'after-sweep\t1048576\t1048576\nstart\t1048576\t9437184\nafter-deploy\t3145728\t7340032\nafter-sweep\t2097152\t8388608\n' \
    >"$KOLLA_OUT/disk.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_eq "the timings table" '| Phase | Seconds |
| --- | --- |
| sweep | 30 |
| prepare-target | 12 |
| deploy | 100 |
| post-deploy | 3 |' "$(record_section Timings)"
  soft assert_eq "the disk table" '| Point | Used GiB | Free GiB |
| --- | --- | --- |
| after-sweep | 2.0 | 8.0 |
| start | 1.0 | 9.0 |
| after-deploy | 3.0 | 7.0 |' "$(record_section Disk)"
  soft assert_contains "the duration leaves the sweep out" "$(answer 'Duration and disk')" \
    "115 s (1.9 min) to deploy; 2.0 GiB more used after deploy than at start"
}

@test "a failed phase answers no and marks the duration incomplete" {
  printf 'prepare-target\t12\ninstall-kolla-ansible\t95\nprechecks\t40\npull\tfailed\nsweep\t30\n' >"$KOLLA_OUT/timings.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_contains "deploys as is" "$(answer 'Deploys as is')" \
    "Deploys as is: no, pull failed ("
  soft assert_contains "duration" "$(answer 'Duration and disk')" \
    "Duration and disk: 147 s (2.5 min) to deploy, incomplete; not measured"
}

@test "a run that stops between phases answers that it stopped" {
  printf 'prepare-target\t12\ninstall-kolla-ansible\t95\n' >"$KOLLA_OUT/timings.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_contains "deploys as is" "$(answer 'Deploys as is')" \
    "Deploys as is: no, stopped after install-kolla-ansible ("
}

@test "a missing korc.tsv renders not measured under K-ORC and exits 0" {
  write_full_fixture
  rm "$KOLLA_OUT/korc.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_eq "the K-ORC section" "not measured" "$(record_section K-ORC)"
  soft assert_eq "the K-ORC answer" \
    '- K-ORC deletes an adopted row: not measured (`korc.tsv`)' "$(answer 'K-ORC deletes an adopted row')"
  soft assert_eq "the section and the answer only" 2 "$(grep -c 'not measured' "$KOLLA_OUT/record.md")"
}

@test "a korc.tsv with the commit line only renders and exits 0" {
  printf '# k-orc commit bce09a0 (deploy/bases/operators/sources/k-orc.yaml)\n' >"$KOLLA_OUT/korc.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_not_contains "no warning" "$output" "::warning::"
  soft assert_eq "the K-ORC section" 'k-orc commit bce09a0 (deploy/bases/operators/sources/k-orc.yaml)
| Kind | Case | Adopted | Row after delete | Expected | Result |
| --- | --- | --- | --- | --- | --- |' "$(record_section K-ORC)"
  soft assert_contains "the K-ORC answer" "$(answer 'K-ORC deletes an adopted row')" \
    "K-ORC deletes an adopted row: not measured"
}

@test "an empty directory renders not measured everywhere and exits 0" {
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_not_contains "no warning" "$output" "::warning::"
  assert_eq "the headings" "$HEADINGS" "$(grep '^## ' "$KOLLA_OUT/record.md")"
  local heading
  while IFS= read -r heading; do
    soft assert_eq "the section ${heading#\#\# }" "not measured" "$(record_section "${heading#\#\# }")"
  done <<<"$(grep '^## ' "$KOLLA_OUT/record.md" | grep -v '^## Answers$')"
  soft assert_eq "every answer" 6 "$(record_section Answers | grep -c '^- [^:]*: not measured (')"
}

@test "a K-ORC row left after a managed delete answers no" {
  printf '# k-orc commit bce09a0 (x)\nService\tmanaged-delete\tyes\tpresent\tabsent\tdiffer\nEndpoint\tmanaged-delete\tyes\tabsent\tabsent\tmatch\n' \
    >"$KOLLA_OUT/korc.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_contains "the K-ORC answer" "$(answer 'K-ORC deletes an adopted row')" \
    "K-ORC deletes an adopted row: no; Service adopted yes, row present, Endpoint adopted yes, row absent"
}

@test "a failed pod check answers no and names the check" {
  printf 'pod\tkeystone-version\thttp://v/v3\tok\t200\npod\tmariadb\t198.18.0.10:3306\tfail\trefused\ntarget\tnodeport\thttp://n/\tok\t200\n' \
    >"$KOLLA_OUT/reach.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_contains "the reach answer" "$(answer 'Pods reach Keystone and MariaDB, and the deployment reaches a Service')" \
    ": no; pods: failed mariadb; NodePort from the target: ok; ClusterIP from the target: not measured"
}

@test "clean audits after an interruption answer yes" {
  printf 'interrupted at mariadb after 300s\n' >"$KOLLA_OUT/interrupt.txt"
  printf 'audit: no residue\n' >"$KOLLA_OUT/audit-interrupted.txt"
  printf 'note: package python3-dbus is installed\naudit: no residue\n' >"$KOLLA_OUT/audit-final.txt"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_contains "the residue answer" "$(answer 'Nothing left behind')" \
    "Nothing left behind: yes; interrupted at mariadb after 300s; residue after the interruption: 0, at the end: 0"
}

@test "clean audits without interrupt.txt answer unclear" {
  printf 'audit: no residue\n' >"$KOLLA_OUT/audit-interrupted.txt"
  printf 'audit: no residue\n' >"$KOLLA_OUT/audit-final.txt"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_contains "the residue answer" "$(answer 'Nothing left behind')" \
    "Nothing left behind: unclear; not measured; residue after the interruption: 0, at the end: 0"
}

@test "managed-delete rows that timed out answer unclear" {
  printf '# k-orc commit bce09a0 (x)\nService\tmanaged-delete\tno\ttimeout\tabsent\tdiffer\nEndpoint\tmanaged-delete\tyes\tunknown\tabsent\tdiffer\n' \
    >"$KOLLA_OUT/korc.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_contains "the K-ORC answer" "$(answer 'K-ORC deletes an adopted row')" \
    "K-ORC deletes an adopted row: unclear; Service adopted no, row timeout, Endpoint adopted yes, row unknown"
}

@test "an Endpoint row without the Region answers unclear, not yes" {
  # hack/ci-kolla-probe.sh writes no-region when the Region import is not
  # Available, and applies no Endpoint CR.
  printf '# k-orc commit bce09a0 (x)\nService\tmanaged-delete\tyes\tabsent\tabsent\tmatch\nEndpoint\tmanaged-delete\tno\tno-region\tabsent\tdiffer\n' \
    >"$KOLLA_OUT/korc.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_contains "the K-ORC answer" "$(answer 'K-ORC deletes an adopted row')" \
    "K-ORC deletes an adopted row: unclear; Service adopted yes, row absent, Endpoint adopted no, row no-region"
}

@test "a managed-delete row K-ORC did not adopt answers unclear, not no" {
  # K-ORC created a row of its own and deleted it; the seeded row stayed.
  printf '# k-orc commit bce09a0 (x)\nService\tmanaged-delete\tno\tpresent\tabsent\tdiffer\nEndpoint\tmanaged-delete\tyes\tabsent\tabsent\tmatch\n' \
    >"$KOLLA_OUT/korc.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  assert_contains "the K-ORC answer" "$(answer 'K-ORC deletes an adopted row')" \
    "K-ORC deletes an adopted row: unclear, not adopted; Service adopted no, row present, Endpoint adopted yes, row absent"
}

@test "timings with sweep rows only answer no phase ran, with no duration" {
  printf 'sweep\t20\nsweep\t25\n' >"$KOLLA_OUT/timings.tsv"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_contains "deploys as is" "$(answer 'Deploys as is')" \
    "Deploys as is: no phase ran ("
  soft assert_contains "no duration" "$(answer 'Duration and disk')" "Duration and disk: not measured; not measured"
}

@test "an interrupted run that ended early answers with its line" {
  # The interrupt step failed, so the deployment and its timings never ran.
  printf 'sweep\t20\nsweep\t25\n' >"$KOLLA_OUT/timings.tsv"
  printf 'sequence ended (exit 2) before mariadb after 95s\n' >"$KOLLA_OUT/interrupt.txt"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_contains "deploys as is" "$(answer 'Deploys as is')" \
    "Deploys as is: sequence ended (exit 2) before mariadb after 95s ("
  soft assert_contains "residue" "$(answer 'Nothing left behind')" \
    "Nothing left behind: unclear; sequence ended (exit 2) before mariadb after 95s"
}

@test "an interrupted run whose prepare-target failed answers with its line" {
  # The interrupt step failed before the sequence, so neither env.txt nor
  # the deployment's timings exist, only the sweep rows.
  printf 'sweep\t20\n' >"$KOLLA_OUT/timings.tsv"
  printf 'prepare-target failed (exit 1) before mariadb\n' >"$KOLLA_OUT/interrupt.txt"
  run "$RECORD_SH"
  assert_eq "exit status" 0 "$status"
  soft assert_contains "deploys as is" "$(answer 'Deploys as is')" \
    "Deploys as is: prepare-target failed (exit 1) before mariadb ("
  soft assert_contains "residue" "$(answer 'Nothing left behind')" \
    "Nothing left behind: unclear; prepare-target failed (exit 1) before mariadb"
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
