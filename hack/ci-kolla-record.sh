#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-record.sh — Render the record of the brownfield Kolla leg
# (#1951) from the measurement files in KOLLA_OUT.
#
# hack/ci-kolla-deploy.sh, hack/ci-kolla-sweep.sh and hack/ci-kolla-probe.sh
# write their measurements into KOLLA_OUT. This script reads them and writes
# KOLLA_OUT/record.md, with the headings Environment, Answers, Timings, Disk,
# Images and volumes, Memory, Reachability, RabbitMQ, K-ORC and Residue in
# that order. Answers holds one line per question of the spike, each with its
# verdict and the files it comes from. A file that does not exist renders as
# `not measured`, under its heading and in the answers. timings.tsv and
# disk.tsv count the last row of each name: a job sweeps three times.
#
# It exits 0 with whatever it finds, so a failed run still uploads a record; a
# section that a command fails in keeps what it printed and warns. The
# spike's issue comment is written by hand from the record.
#
# Optional env vars:
#   KOLLA_OUT — measurement directory (default: _output/brownfield-kolla)
#
# Usage:
#   hack/ci-kolla-record.sh
#
# Exit codes:
#   0 — record.md written
#   2 — usage error

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/ci-kolla-common.sh
source "${SCRIPT_DIR}/ci-kolla-common.sh"

KOLLA_OUT="${KOLLA_OUT:-${KOLLA_OUT_DEFAULT}}"
NOT_MEASURED="not measured"

# ---------------------------------------------------------------------------
# have <file> — Whether the measurement file exists.
# ---------------------------------------------------------------------------
have() {
  [[ -f "${KOLLA_OUT}/$1" ]]
}

# ---------------------------------------------------------------------------
# last_rows <file> — Print the last row of each name of a TSV, in the order
# the names first appear.
# ---------------------------------------------------------------------------
last_rows() {
  awk -F '\t' 'NF > 0 { if (!($1 in row)) order[++n] = $1; row[$1] = $0 }
    END { for (i = 1; i <= n; i++) print row[order[i]] }' "${KOLLA_OUT}/$1"
}

# ---------------------------------------------------------------------------
# table <header> — Render the TSV on stdin as a Markdown table under the
# header, "Name|Name|…". A `|` in a cell is escaped.
# ---------------------------------------------------------------------------
table() {
  awk -F '\t' -v header="$1" '
    BEGIN {
      n = split(header, h, "|")
      line = "|"; rule = "|"
      for (i = 1; i <= n; i++) { line = line " " h[i] " |"; rule = rule " --- |" }
      print line; print rule
    }
    NF == 0 { next }
    {
      line = "|"
      for (i = 1; i <= n; i++) { cell = $i; gsub(/\|/, "\\|", cell); line = line " " cell " |" }
      print line
    }'
}

# ---------------------------------------------------------------------------
# key_values <file> — Print the key=value lines of the file as TSV.
# ---------------------------------------------------------------------------
key_values() {
  awk '{ i = index($0, "="); if (i > 0) print substr($0, 1, i - 1) "\t" substr($0, i + 1) }' "${KOLLA_OUT}/$1"
}

# ---------------------------------------------------------------------------
# text_block <label> <file> — Render a file as a labelled text block.
# ---------------------------------------------------------------------------
text_block() {
  echo "$1 (\`$2\`):"
  echo
  if have "$2"; then
    echo '```text'
    cat "${KOLLA_OUT}/$2"
    echo '```'
  else
    echo "${NOT_MEASURED}"
  fi
  echo
}

# The answers: each prints "<verdict>" or nothing when its files are missing.

answer_deploys() {
  local last phase value verdict interrupt=""
  have timings.tsv || return 0
  last="$(awk -F '\t' '$1 != "sweep" && NF > 0 { phase = $1; value = $2 } END { print phase " " value }' \
    "${KOLLA_OUT}/timings.tsv")"
  phase="${last%% *}"
  value="${last#* }"
  if have interrupt.txt; then
    interrupt="$(head -n 1 "${KOLLA_OUT}/interrupt.txt")"
  fi
  if [[ -z "${phase}" && -n "${interrupt}" && "${interrupt}" != "interrupted at "* ]]; then
    # The interrupted run failed before the interrupt point, in
    # prepare-target or later in the sequence, so no measured run followed:
    # its line names the exit.
    verdict="${interrupt}"
  elif [[ -z "${phase}" ]]; then
    verdict="no phase ran"
  elif [[ "${value}" == failed ]]; then
    verdict="no, ${phase} failed"
  elif [[ "${phase}" == post-deploy ]]; then
    verdict=yes
  else
    verdict="no, stopped after ${phase}"
  fi
  printf '%s' "${verdict}"
}

answer_reach() {
  have reach.tsv || return 0
  awk -F '\t' '
    $1 == "pod" && $4 != "ok" { pods = pods (pods == "" ? "" : ", ") $2 }
    $2 == "nodeport" { nodeport = $4 }
    $2 == "clusterip" { clusterip = $4 }
    END {
      verdict = (pods == "" && nodeport == "ok") ? "yes" : "no"
      printf "%s; pods: %s; NodePort from the target: %s; ClusterIP from the target: %s",
        verdict, (pods == "" ? "every check ok" : "failed " pods),
        (nodeport == "" ? "not measured" : nodeport),
        (clusterip == "ok" ? "ok" : (clusterip == "" ? "not measured" : "fail, a route would be needed"))
    }' "${KOLLA_OUT}/reach.tsv"
}

answer_rabbitmq() {
  local file="${KOLLA_OUT}/rabbitmq.txt"
  have rabbitmq.txt || return 0
  printf '%s; notification driver %s, rabbitmq container %s' \
    "$(sed -n 's/^rabbitmq_left_out=//p' "${file}")" \
    "$(sed -n 's/^notification_driver=//p' "${file}")" \
    "$(sed -n 's/^rabbitmq_container=//p' "${file}")"
}

answer_duration_disk() {
  local duration="${NOT_MEASURED}" disk="${NOT_MEASURED}"
  have timings.tsv || have disk.tsv || return 0
  if have timings.tsv; then
    duration="$(last_rows timings.tsv | awk -F '\t' '
      $1 == "sweep" { next }
      { phases++ }
      $2 ~ /^[0-9]+$/ { sum += $2; next }
      { incomplete = 1 }
      END {
        if (!phases) { printf "not measured"; exit }
        printf "%d s (%.1f min) to deploy%s", sum, sum / 60, (incomplete ? ", incomplete" : "")
      }')"
  fi
  if have disk.tsv; then
    disk="$(last_rows disk.tsv | awk -F '\t' '
      $1 == "start" { start = $2 } $1 == "after-deploy" { end = $2 }
      END {
        if (start == "" || end == "") print "not measured"
        else printf "%.1f GiB more used after deploy than at start", (end - start) / 1048576
      }')"
  fi
  printf '%s; %s' "${duration}" "${disk}"
}

# A managed-delete row K-ORC did not adopt (adopted no, row present or absent)
# says nothing about adopted rows, since K-ORC created and deleted a row of
# its own. Such a row makes the verdict `unclear, not adopted`, never `no`.
# A row without an answer (timeout, unknown, no-region) makes it `unclear`.
answer_korc() {
  have korc.tsv || return 0
  awk -F '\t' '
    /^#/ { next }
    $2 == "managed-delete" {
      seen++
      detail = detail (detail == "" ? "" : ", ") $1 " adopted " $3 ", row " $4
      if ($3 == "yes" && $4 == "absent") deleted++
      if ($3 == "yes" && $4 == "present") kept++
      if ($3 != "yes" && ($4 == "present" || $4 == "absent")) unadopted++
    }
    END {
      if (seen == 0) { printf "not measured"; exit }
      verdict = (deleted == seen) ? "yes" : (kept > 0 ? "no" : (unadopted > 0 ? "unclear, not adopted" : "unclear"))
      printf "%s; %s", verdict, detail
    }' "${KOLLA_OUT}/korc.tsv"
}

# residue_count <file> — Print the number of residue lines of an audit file.
residue_count() {
  if have "$1"; then
    grep -c '^residue:' "${KOLLA_OUT}/$1" || true
  else
    echo "${NOT_MEASURED}"
  fi
}

answer_residue() {
  local interrupted final interrupt="${NOT_MEASURED}" verdict
  have interrupt.txt || have audit-interrupted.txt || have audit-final.txt || return 0
  interrupted="$(residue_count audit-interrupted.txt)"
  final="$(residue_count audit-final.txt)"
  if have interrupt.txt; then
    interrupt="$(head -n 1 "${KOLLA_OUT}/interrupt.txt")"
  fi
  if [[ "${interrupted}" == 0 && "${final}" == 0 && "${interrupt}" == "interrupted at "* ]]; then
    verdict=yes
  elif [[ "${interrupted}" =~ ^[1-9] || "${final}" =~ ^[1-9] ]]; then
    verdict=no
  else
    verdict=unclear
  fi
  printf '%s; %s; residue after the interruption: %s, at the end: %s' \
    "${verdict}" "${interrupt}" "${interrupted}" "${final}"
}

# answer_line <question> <files> <answer function> — One line of Answers.
answer_line() {
  local verdict
  verdict="$("$3")" || true
  printf -- '- %s: %s (%s)\n' "$1" "${verdict:-${NOT_MEASURED}}" "$2"
}

# The sections.

section_environment() {
  if have env.txt; then
    key_values env.txt | table 'Key|Value'
  else
    echo "${NOT_MEASURED}"
  fi
}

section_answers() {
  answer_line "Deploys as is" "\`timings.tsv\`, \`interrupt.txt\`" answer_deploys
  answer_line "Pods reach Keystone and MariaDB, and the deployment reaches a Service" "\`reach.tsv\`" answer_reach
  answer_line "RabbitMQ left out" "\`rabbitmq.txt\`" answer_rabbitmq
  answer_line "Duration and disk" "\`timings.tsv\`, \`disk.tsv\`" answer_duration_disk
  answer_line "K-ORC deletes an adopted row" "\`korc.tsv\`" answer_korc
  answer_line "Nothing left behind" "\`interrupt.txt\`, \`audit-interrupted.txt\`, \`audit-final.txt\`" answer_residue
}

section_timings() {
  if have timings.tsv; then
    last_rows timings.tsv | table 'Phase|Seconds'
  else
    echo "${NOT_MEASURED}"
  fi
}

section_disk() {
  if have disk.tsv; then
    last_rows disk.tsv | awk -F '\t' '{ printf "%s\t%.1f\t%.1f\n", $1, $2 / 1048576, $3 / 1048576 }' |
      table 'Point|Used GiB|Free GiB'
  else
    echo "${NOT_MEASURED}"
  fi
}

section_images_volumes() {
  if ! have images.tsv && ! have volumes.tsv; then
    echo "${NOT_MEASURED}"
    return 0
  fi
  if have images.tsv; then
    table 'Repository|Tag|Digest|Size' <"${KOLLA_OUT}/images.tsv"
  else
    echo "Images: ${NOT_MEASURED}"
  fi
  echo
  if have volumes.tsv; then
    table 'Volume|Size' <"${KOLLA_OUT}/volumes.tsv"
  else
    echo "Volumes: ${NOT_MEASURED}"
  fi
}

section_memory() {
  local names
  if ! have memory.tsv && ! have containers.txt; then
    echo "${NOT_MEASURED}"
    return 0
  fi
  if have containers.txt; then
    names="$(sed '/^$/d' "${KOLLA_OUT}/containers.txt" | paste -sd, - | sed 's/,/, /g')"
    echo "Containers that run after deploy: ${names:-none}."
  else
    echo "Containers that run after deploy: ${NOT_MEASURED}."
  fi
  echo
  if have memory.tsv; then
    table 'Container|Memory|CPU' <"${KOLLA_OUT}/memory.tsv"
  else
    echo "Memory: ${NOT_MEASURED}"
  fi
}

section_reachability() {
  if have reach.tsv; then
    table 'Direction|Target|Address|Result|Detail' <"${KOLLA_OUT}/reach.tsv"
  else
    echo "${NOT_MEASURED}"
  fi
}

section_rabbitmq() {
  if have rabbitmq.txt; then
    key_values rabbitmq.txt | table 'Key|Value'
  else
    echo "${NOT_MEASURED}"
  fi
}

section_korc() {
  if have korc.tsv; then
    sed -n 's/^# *//p' "${KOLLA_OUT}/korc.tsv"
    echo
    awk '!/^#/' "${KOLLA_OUT}/korc.tsv" | table 'Kind|Case|Adopted|Row after delete|Expected|Result'
  else
    echo "${NOT_MEASURED}"
  fi
}

section_residue() {
  if ! have interrupt.txt && ! have audit-interrupted.txt && ! have audit-final.txt; then
    echo "${NOT_MEASURED}"
    return 0
  fi
  text_block "Interrupted deployment" interrupt.txt
  text_block "Audit after the interruption" audit-interrupted.txt
  text_block "Audit of the runner" audit-final.txt
}

# ---------------------------------------------------------------------------
# section <heading> <function> — Print the heading and the section. A command
# that fails inside a section does not stop the record: the section keeps what
# it printed and the script warns.
# ---------------------------------------------------------------------------
section() {
  printf '\n## %s\n\n' "$1"
  if ! "$2"; then
    echo "::warning::hack/ci-kolla-record.sh: the section $1 is incomplete" >&2
  fi
}

usage_error() {
  echo "::error::hack/ci-kolla-record.sh: $1; usage: hack/ci-kolla-record.sh" >&2
  exit 2
}

main() {
  [[ "$#" -eq 0 ]] || usage_error "no argument expected, got '$1'"
  mkdir -p "${KOLLA_OUT}"

  {
    echo "# Brownfield Kolla record"
    section Environment section_environment
    section Answers section_answers
    section Timings section_timings
    section Disk section_disk
    section "Images and volumes" section_images_volumes
    section Memory section_memory
    section Reachability section_reachability
    section RabbitMQ section_rabbitmq
    section K-ORC section_korc
    section Residue section_residue
  } >"${KOLLA_OUT}/record.md"
  echo "Wrote ${KOLLA_OUT}/record.md"
}

main "$@"
