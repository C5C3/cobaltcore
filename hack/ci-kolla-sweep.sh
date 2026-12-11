#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-sweep.sh — Remove what the brownfield Kolla test bed (#1951)
# left on a runner, or list it.
#
# The `self-hosted` runners are reused between jobs and keep whatever a job
# leaves behind. A Kolla job that GitHub cancels, or that hits its wall, never
# reaches its own cleanup and leaves the target container brownfield-kolla-host
# running, with a MariaDB volume and several GiB of images inside. This script
# therefore takes no state from the job that made the mess. It removes what
# hack/ci-kolla-deploy.sh creates, in this order, and skips a step with
# nothing to do:
#
#   1. Every container attached to a network labelled
#      cobaltcore.brownfield-kolla=true without carrying the label itself (the
#      kind node) is disconnected first. Then the containers, volumes and networks
#      with the label go, then the image cobaltcore/brownfield-kolla-host:local.
#      Kolla-Ansible's containers, volumes and images live in the target's
#      Docker, on the labelled volume, and go with it.
#   2. /tmp/brownfield-kolla and KOLLA_WORK, which holds target.env.
#
# `kolla-ansible destroy` is not used: removing the target takes everything
# Kolla-Ansible made with it.
#
# hack/ci-create-kind-cluster.sh runs the sweep in front of every e2e job's kind
# cluster, with KOLLA_OUT and KOLLA_AUDIT_FILE unset, so the next job on a
# runner removes what a lost Kolla job left there.
#
# Docker is the runner user's own daemon, so the sweep needs no sudo. A
# removal that fails is logged and left to the audit, which runs after the
# sweep and gives the exit status. A docker command that cannot list what is
# there ends the script with exit 1, since an empty list would read as a clean
# runner.
#
# --audit changes nothing. It prints `residue: <kind> <name>` for each leftover
# of the kinds above and exits 1 when there is one. A loaded ip_vs module
# prints as a `note:` line and does not fail it: Kolla-Ansible's modprobe in
# the privileged target loads ip_vs into the runner's kernel, and nothing
# records whether it was loaded before.
#
# Optional env vars:
#   KOLLA_WORK        — working directory of hack/ci-kolla-deploy.sh (default:
#                       ${RUNNER_TEMP:-/tmp}/brownfield-kolla)
#   KOLLA_OUT         — measurement directory. When set, every sweep appends
#                       `sweep<TAB><seconds>` to timings.tsv and an
#                       `after-sweep<TAB><used KiB><TAB><free KiB>` row to
#                       disk.tsv; hack/ci-kolla-record.sh reads the last
#                       row of each name
#   KOLLA_AUDIT_FILE  — file the audit writes its output to as well
#   KOLLA_HOST_ROOT   — prefix of every host path the script reads or removes
#                       (default: empty), for tests/unit/hack/ci_kolla_sweep.bats
#
# Usage:
#   hack/ci-kolla-sweep.sh [--audit]
#
# Exit codes:
#   0 — nothing of the test bed is left on the runner
#   1 — a leftover is still there, or docker cannot list what is there
#   2 — usage error, or docker is not on PATH

set -euo pipefail

# Without dirname: the docker check below must be the first thing that needs
# PATH.
case "${BASH_SOURCE[0]}" in
  */*) SCRIPT_DIR="${BASH_SOURCE[0]%/*}" ;;
  *) SCRIPT_DIR=. ;;
esac
# shellcheck source=hack/ci-kolla-common.sh
source "${SCRIPT_DIR}/ci-kolla-common.sh"

KOLLA_OUT="${KOLLA_OUT:-}"
KOLLA_AUDIT_FILE="${KOLLA_AUDIT_FILE:-}"

# The default KOLLA_WORK outside a job, before KOLLA_HOST_ROOT is put in front.
TMP_WORK=/tmp/brownfield-kolla

# Attempts and spacing of `docker rm -f -v`, for the daemon's missing exit
# event that hack/ci-reset-kind-cluster.sh describes.
RM_ATTEMPTS=3
RM_RETRY_DELAY=5

# Set by run_audit: the number of residue lines it printed.
AUDIT_RESIDUE=0

# ---------------------------------------------------------------------------
# usage_error <message> — Report a usage error and exit 2.
# ---------------------------------------------------------------------------
usage_error() {
  echo "::error::hack/ci-kolla-sweep.sh: $*" >&2
  exit 2
}

# ---------------------------------------------------------------------------
# present <path> — Whether the path exists, a dangling link included.
# ---------------------------------------------------------------------------
present() {
  [[ -e "$1" || -L "$1" ]]
}

# ---------------------------------------------------------------------------
# docker_list <docker args…> — Print what the docker command prints. A failure
# is an annotation and exit 1: the caller assigns the output, so the failed
# assignment ends the script under set -e.
# ---------------------------------------------------------------------------
docker_list() {
  local out
  if ! out="$(docker "$@")"; then
    echo "::error::hack/ci-kolla-sweep.sh: docker $* failed; the runner cannot be checked" >&2
    exit 1
  fi
  printf '%s' "${out}"
}

# The lists below print one name per line, nothing when there is none.
kolla_containers() { docker_list ps -a --filter "label=${KOLLA_LABEL}" --format '{{.Names}}'; }
kolla_volumes() { docker_list volume ls -q --filter "label=${KOLLA_LABEL}"; }
kolla_networks() { docker_list network ls --filter "label=${KOLLA_LABEL}" --format '{{.Name}}'; }
# Every image as "<repository>:<tag> <id>".
all_images() { docker_list image ls --format '{{.Repository}}:{{.Tag}} {{.ID}}'; }

# ---------------------------------------------------------------------------
# work_dirs — Print the working directories of the deploy script that exist:
# /tmp/brownfield-kolla and KOLLA_WORK, once when they are the same.
# ---------------------------------------------------------------------------
work_dirs() {
  local tmp
  tmp="$(root_path "${TMP_WORK}")"
  if present "${tmp}"; then
    printf '%s\n' "${tmp}"
  fi
  if [[ "${KOLLA_WORK}" != "${tmp}" ]] && present "${KOLLA_WORK}"; then
    printf '%s\n' "${KOLLA_WORK}"
  fi
}

# ---------------------------------------------------------------------------
# prefix_lines <kind> <lines> — Print "<kind> <line>" for each non-empty line.
# ---------------------------------------------------------------------------
prefix_lines() {
  local line
  while IFS= read -r line; do
    [[ -z "${line}" ]] || echo "$1 ${line}"
  done <<<"$2"
}

# ---------------------------------------------------------------------------
# unrooted <lines> — Print each non-empty line without a leading
# KOLLA_HOST_ROOT, the form every path of the audit takes.
# ---------------------------------------------------------------------------
unrooted() {
  local line
  while IFS= read -r line; do
    [[ -z "${line}" ]] || printf '%s\n' "${line#"${KOLLA_HOST_ROOT}"}"
  done <<<"$1"
}

# ---------------------------------------------------------------------------
# run_audit — Print one `residue:` line per leftover and the `note:` line,
# also into KOLLA_AUDIT_FILE when set, and set AUDIT_RESIDUE. Called plainly,
# never in a condition, so a failed docker list ends the script.
# ---------------------------------------------------------------------------
run_audit() {
  local lines=() containers volumes networks images work line image report

  containers="$(kolla_containers)"
  volumes="$(kolla_volumes)"
  networks="$(kolla_networks)"
  images="$(all_images)"
  work="$(unrooted "$(work_dirs)")"

  while IFS= read -r line; do
    [[ -z "${line}" ]] || lines+=("residue: ${line}")
  done <<EOF
$(prefix_lines container "${containers}")
$(prefix_lines volume "${volumes}")
$(prefix_lines network "${networks}")
$(prefix_lines directory "${work}")
EOF
  while read -r image _; do
    if [[ "${image}" == "${KOLLA_TARGET_IMAGE}" ]]; then
      lines+=("residue: image ${image}")
    fi
  done <<<"${images}"
  AUDIT_RESIDUE="${#lines[@]}"

  if [[ -r "$(root_path /proc/modules)" ]] &&
    awk '$1 == "ip_vs" { found = 1 } END { exit !found }' "$(root_path /proc/modules)"; then
    lines+=("note: module ip_vs is loaded")
  fi

  if ((AUDIT_RESIDUE == 0)); then
    lines+=("audit: no residue")
  else
    lines+=("audit: ${AUDIT_RESIDUE} residue")
  fi
  report="$(printf '%s\n' "${lines[@]}")"
  printf '%s\n' "${report}"
  if [[ -n "${KOLLA_AUDIT_FILE}" ]]; then
    mkdir -p "$(dirname "${KOLLA_AUDIT_FILE}")"
    printf '%s\n' "${report}" >"${KOLLA_AUDIT_FILE}"
  fi
}

# ---------------------------------------------------------------------------
# remove_containers — Force-remove the labelled containers, retrying while any
# are left. What is left after the last attempt is for the audit to report.
# ---------------------------------------------------------------------------
remove_containers() {
  local names attempt=1
  while :; do
    names="$(kolla_containers)"
    [[ -n "${names}" ]] || return 0
    if ((attempt > RM_ATTEMPTS)); then
      log "WARNING: ${names//$'\n'/ } still present after ${RM_ATTEMPTS} attempts."
      return 0
    fi
    if ((attempt > 1)); then
      log "${names//$'\n'/ } still present, retrying the removal (attempt ${attempt}/${RM_ATTEMPTS})."
      sleep "${RM_RETRY_DELAY}"
    fi
    log "docker rm -f -v ${names//$'\n'/ }"
    # shellcheck disable=SC2086 # word splitting is how the names are passed
    docker rm -f -v ${names} >/dev/null || log "WARNING: docker rm -f -v failed."
    attempt=$((attempt + 1))
  done
}

# ---------------------------------------------------------------------------
# sweep_kolla_objects — Step 1.
# ---------------------------------------------------------------------------
sweep_kolla_objects() {
  local networks containers net attached name volumes images
  networks="$(kolla_networks)"
  containers="$(kolla_containers)"
  while IFS= read -r net; do
    [[ -n "${net}" ]] || continue
    attached="$(docker_list network inspect --format '{{range .Containers}}{{println .Name}}{{end}}' "${net}")"
    while IFS= read -r name; do
      [[ -n "${name}" ]] || continue
      if ! grep -qxF -- "${name}" <<<"${containers}"; then
        log "docker network disconnect -f ${net} ${name}"
        docker network disconnect -f "${net}" "${name}" ||
          log "WARNING: disconnecting ${name} from ${net} failed."
      fi
    done <<<"${attached}"
  done <<<"${networks}"

  remove_containers

  volumes="$(kolla_volumes)"
  if [[ -n "${volumes}" ]]; then
    log "docker volume rm ${volumes//$'\n'/ }"
    # shellcheck disable=SC2086 # word splitting is how the names are passed
    docker volume rm ${volumes} >/dev/null || log "WARNING: docker volume rm failed."
  fi
  if [[ -n "${networks}" ]]; then
    log "docker network rm ${networks//$'\n'/ }"
    # shellcheck disable=SC2086 # word splitting is how the names are passed
    docker network rm ${networks} >/dev/null || log "WARNING: docker network rm failed."
  fi
  images="$(all_images)"
  if grep -q "^${KOLLA_TARGET_IMAGE} " <<<"${images}"; then
    log "docker image rm ${KOLLA_TARGET_IMAGE}"
    docker image rm "${KOLLA_TARGET_IMAGE}" >/dev/null || log "WARNING: docker image rm ${KOLLA_TARGET_IMAGE} failed."
  fi
}

# ---------------------------------------------------------------------------
# sweep_dirs — Step 2.
# ---------------------------------------------------------------------------
sweep_dirs() {
  local dirs d
  dirs="$(work_dirs)"
  while IFS= read -r d; do
    [[ -n "${d}" ]] || continue
    log "Removing ${d}"
    rm -rf "${d}" || log "WARNING: removing ${d} failed."
  done <<<"${dirs}"
}

# ---------------------------------------------------------------------------
# append_measurements <start epoch> — With KOLLA_OUT set, append the sweep's
# duration and the disk use under Docker's data root after it.
# ---------------------------------------------------------------------------
append_measurements() {
  local data_root out row
  [[ -n "${KOLLA_OUT}" ]] || return 0
  mkdir -p "${KOLLA_OUT}"
  printf 'sweep\t%s\n' "$(($(date +%s) - $1))" >>"${KOLLA_OUT}/timings.tsv"
  if data_root="$(docker info --format '{{.DockerRootDir}}' 2>/dev/null)" &&
    out="$(df -Pk "${data_root}" 2>/dev/null)" &&
    row="$(awk 'NR == 2 && $3 ~ /^[0-9]+$/ && $4 ~ /^[0-9]+$/ { print $3 "\t" $4 }' <<<"${out}")" &&
    [[ -n "${row}" ]]; then
    printf 'after-sweep\t%s\n' "${row}" >>"${KOLLA_OUT}/disk.tsv"
  else
    echo "::warning::hack/ci-kolla-sweep.sh: the disk use under Docker's data root could not be measured" >&2
  fi
}

main() {
  local audit_only=false start
  case "${1:-}" in
    "") ;;
    --audit) audit_only=true ;;
    *) usage_error "unknown argument '$1'; usage: hack/ci-kolla-sweep.sh [--audit]" ;;
  esac
  [[ "$#" -le 1 ]] || usage_error "too many arguments; usage: hack/ci-kolla-sweep.sh [--audit]"
  command -v docker >/dev/null 2>&1 || usage_error "docker is not on PATH"

  if [[ "${audit_only}" == true ]]; then
    run_audit
    exit $((AUDIT_RESIDUE > 0))
  fi

  start="$(date +%s)"
  sweep_kolla_objects
  sweep_dirs

  log "Auditing the runner"
  run_audit
  append_measurements "${start}"
  exit $((AUDIT_RESIDUE > 0))
}

main "$@"
