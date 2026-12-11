#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-record.sh — Render the record of the brownfield Kolla leg
# (#1951) from the measurement files in KOLLA_OUT.
#
# hack/ci-kolla-deploy.sh, hack/ci-kolla-sweep.sh, hack/ci-kolla-probe.sh and
# the suite tests/e2e-brownfield-kolla/ write their measurements into
# KOLLA_OUT. This script reads them and writes KOLLA_OUT/record.md, with the
# headings Environment, Timings, Disk, Images and volumes, Memory,
# Reachability, Load and Residue in that order. Load renders load.tsv, the
# summary of the suite's load, as a table Stream | ok | failed; Residue
# renders audit-final.txt, the audit after the last sweep. A file that does
# not exist renders as `not measured` under its heading. timings.tsv and
# disk.tsv count the last row of each name, so a repeated phase shows once.
#
# It exits 0 with whatever it finds, so a failed run still uploads a record; a
# section that a command fails in keeps what it printed and warns.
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

# The sections.

section_environment() {
  if have env.txt; then
    key_values env.txt | table 'Key|Value'
  else
    echo "${NOT_MEASURED}"
  fi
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

section_load() {
  if have load.tsv; then
    table 'Stream|ok|failed' <"${KOLLA_OUT}/load.tsv"
  else
    echo "${NOT_MEASURED}"
  fi
}

section_residue() {
  if have audit-final.txt; then
    echo "Audit of the runner (\`audit-final.txt\`):"
    echo
    echo '```text'
    cat "${KOLLA_OUT}/audit-final.txt"
    echo '```'
  else
    echo "${NOT_MEASURED}"
  fi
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
    section Timings section_timings
    section Disk section_disk
    section "Images and volumes" section_images_volumes
    section Memory section_memory
    section Reachability section_reachability
    section Load section_load
    section Residue section_residue
  } >"${KOLLA_OUT}/record.md"
  echo "Wrote ${KOLLA_OUT}/record.md"
}

main "$@"
