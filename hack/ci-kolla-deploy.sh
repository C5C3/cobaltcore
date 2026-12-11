#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-deploy.sh — Deploy a Kolla-Ansible Keystone at release 2026.1
# beside the kind cluster for the brownfield Kolla leg (#1951), and measure
# the deployment.
#
# The target is the privileged systemd container brownfield-kolla-host
# (198.18.0.10) with a Docker daemon of its own, on the Docker network
# brownfield-kolla (198.18.0.0/24) that the kind node joins. The VIP is
# 198.18.0.250, in the half of the subnet Docker never hands out. The
# container runs privileged because systemd is its PID 1, its dockerd mounts
# overlays and writes iptables rules, keepalived needs NET_ADMIN for VRRP, and
# Kolla-Ansible's `modprobe ip_vs` loads the module into the runner's kernel.
# Its image cobaltcore/brownfield-kolla-host:local is a test fixture built
# from the Dockerfile below on the pinned BASE_IMAGE, with its packages from
# the pinned APT_SNAPSHOT, and never pushed. The script makes every mount in
# the container shared: kolla_toolbox binds /run with shared
# propagation, and systemd does not make / shared inside a container.
#
# Inside the container the script installs Kolla-Ansible at KOLLA_ANSIBLE_REF
# into a venv with the system site packages (Kolla-Ansible's systemd module
# imports dbus) and the Python packages of hack/ci-kolla-constraints.txt, and
# the Ansible collections of hack/ci-kolla-collections.yml in place of
# `kolla-ansible install-deps`, whose version ranges float. It renders
# globals.yml, takes the all-in-one inventory and passwords.yml from the
# installed package, fills the passwords with kolla-genpwd, and runs
#
#   kolla-ansible prechecks --use-test-images, pull, deploy, post-deploy
#
# with the venv's Python as ansible_python_interpreter and the venv's bin first
# on PATH. --use-test-images lets the prechecks accept the
# quay.io/openstack.kolla images. Their 2026.1 tags are rebuilt daily, quay.io
# serves no manifest a tag moved away from, and Kolla-Ansible cannot pull by
# digest, so the tags float and images.tsv records the digests each run
# pulled. `bootstrap-servers` never runs: it reconfigures Docker and edits
# /etc/hosts, and the container brings a working Docker.
#
# Measurements, one file each in KOLLA_OUT:
#   timings.tsv     <phase><TAB><seconds> for prepare-target,
#                   install-kolla-ansible, prechecks, pull, deploy and
#                   post-deploy; a failed phase gets `failed` and the script
#                   exits 1 after writing it
#   disk.tsv        <point><TAB><used KiB><TAB><free KiB> of the filesystem
#                   under the runner's Docker data root at start, after-pull
#                   and after-deploy
#   images.tsv      repository, tag, digest and size of every Kolla image of
#                   the target's Docker
#   volumes.tsv     name and size of every kolla_managed volume
#   memory.tsv      one `docker stats --no-stream` line per Kolla container
#   containers.txt  the Kolla containers that run after deploy
#   env.txt         key=value facts about the runner and the target; a fact
#                   whose command fails reads `unknown`
# timings.tsv and disk.tsv start empty on each run. A measurement that fails
# is a warning and leaves its file out. $KOLLA_WORK/target.env (mode 600, not
# in KOLLA_OUT) holds KOLLA_API_ADDRESS, KOLLA_VIP and KOLLA_ADMIN_PASSWORD for
# hack/ci-kolla-probe.sh; the password is masked in the log. KOLLA_WORK is
# mode 700.
#
# With KOLLA_INTERRUPT_AT_CONTAINER=<name> the script prepares the target, runs
# the rest of the sequence in a process group of its own, polls the target's
# Docker for a container of that name every two seconds and sends the group
# KILL once it appears, the way a cancelled job ends: nothing gets to clean
# up. It then writes `interrupted at <name> after <seconds>s` to
# interrupt.txt, the only file of KOLLA_OUT it writes in this mode, and exits
# 0. When preparing the target fails, the line is `prepare-target failed
# (exit <n>) before <name>` instead, and when the sequence ends before the
# container appears, it is `sequence ended (exit <n>) before <name> after
# <seconds>s`; both exit 1. The processes inside brownfield-kolla-host keep running
# until the sweep removes the container.
#
# Optional env vars:
#   KOLLA_OUT                     — measurement directory (default:
#                                   _output/brownfield-kolla)
#   KOLLA_WORK                    — working directory, not uploaded (default:
#                                   ${RUNNER_TEMP:-/tmp}/brownfield-kolla)
#   KOLLA_INTERRUPT_AT_CONTAINER  — interrupt at this container, see above
#   KIND_CLUSTER                  — kind cluster whose node joins the network
#                                   brownfield-kolla (default: cobaltcore)
#   KOLLA_HOST_ROOT               — prefix of the host files read (default:
#                                   empty), for the tests
#
# Usage:
#   hack/ci-kolla-deploy.sh
#
# Exit codes:
#   0 — deployed, or interrupted as asked
#   1 — a step failed
#   2 — usage error

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/ci-kolla-common.sh
source "${SCRIPT_DIR}/ci-kolla-common.sh"

# No Renovate rule for the pins of this script and its two pin files: the e2e
# leg that keeps the deployment owns them (#1951).
# stable/2026.1 of https://opendev.org/openstack/kolla-ansible, read on
# 2026-12-10.
KOLLA_ANSIBLE_REF="6b50dc55ab9667d0297f07b2f18c2a88a877f146"
KOLLA_ANSIBLE_URL="https://opendev.org/openstack/kolla-ansible"
# ubuntu:24.04 on 2026-12-11, the base Kolla run 48657120306 built from. Its
# packages date from 2026-11-20.
BASE_IMAGE="ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391"
# The snapshot of the Ubuntu archive (snapshot.ubuntu.com) the target's
# packages come from. It must not be older than BASE_IMAGE's packages: an
# older snapshot cannot satisfy the exact versions they depend on, and apt
# fails with "held broken packages".
APT_SNAPSHOT="20261211T000000Z"
CONSTRAINTS_FILE="${SCRIPT_DIR}/ci-kolla-constraints.txt"
COLLECTIONS_FILE="${SCRIPT_DIR}/ci-kolla-collections.yml"
KOLLA_IMAGE_PREFIX="quay.io/openstack.kolla/"

# The target, and where the pin files go inside it.
API_ADDRESS=198.18.0.10
VIP=198.18.0.250
INTERFACE=eth0
VENV=/opt/kolla-venv
CONFIG_DIR=/etc/kolla
PIN_DIR=/opt/brownfield-kolla

# Polls of the target's Docker: the wait for its daemon and the interrupt.
POLL_SECONDS=2
TARGET_DOCKER_TRIES=60

KOLLA_INTERRUPT_AT_CONTAINER="${KOLLA_INTERRUPT_AT_CONTAINER:-}"
KOLLA_OUT="${KOLLA_OUT:-${KOLLA_OUT_DEFAULT}}"

# ---------------------------------------------------------------------------
# fail <message> — Report a failed step and exit 1.
# ---------------------------------------------------------------------------
fail() {
  echo "::error::hack/ci-kolla-deploy.sh: $*" >&2
  exit 1
}

# ---------------------------------------------------------------------------
# usage_error <message> — Report a usage error and exit 2.
# ---------------------------------------------------------------------------
usage_error() {
  echo "::error::hack/ci-kolla-deploy.sh: $*" >&2
  exit 2
}

# ---------------------------------------------------------------------------
# measuring — Whether this run measures, which an interrupted run does not.
# ---------------------------------------------------------------------------
measuring() {
  [[ -z "${KOLLA_INTERRUPT_AT_CONTAINER}" ]]
}

# ---------------------------------------------------------------------------
# target_exec <command…> — Run a command inside brownfield-kolla-host.
# ---------------------------------------------------------------------------
target_exec() {
  docker exec "${KOLLA_TARGET}" "$@"
}

# ---------------------------------------------------------------------------
# target_docker <args…> — The Docker that Kolla-Ansible deploys into.
# ---------------------------------------------------------------------------
target_docker() {
  target_exec docker "$@"
}

# ---------------------------------------------------------------------------
# or_unknown <command…> — Print the first line of the command's output, or
# `unknown` when the command fails or prints nothing, so a fact stays one
# key=value line even when its command prints before it fails.
# ---------------------------------------------------------------------------
or_unknown() {
  local out
  out="$("$@" 2>/dev/null)" || out=""
  out="${out%%$'\n'*}"
  printf '%s\n' "${out:-unknown}"
}

# ---------------------------------------------------------------------------
# venv_run <command> [args…] — Run a command of the venv on the target with
# the venv's bin first on PATH, as in an activated venv. Kolla-Ansible starts
# ansible-galaxy and ansible-playbook by name, and only the venv holds them.
# ---------------------------------------------------------------------------
venv_run() {
  # shellcheck disable=SC2016 # the target's sh expands them
  local run='venv="$1"; cmd="$2"; shift 2; export PATH="${venv}/bin:${PATH}"; exec "${venv}/bin/${cmd}" "$@"'
  target_exec sh -c "${run}" venv-run "${VENV}" "$@"
}

# ---------------------------------------------------------------------------
# kolla_cmd <subcommand> [args…] — Run kolla-ansible on the target with the
# all-in-one inventory and the venv's Python.
# ---------------------------------------------------------------------------
kolla_cmd() {
  venv_run kolla-ansible "$@" -i "${VENV}/share/kolla-ansible/ansible/inventory/all-in-one" \
    -e "ansible_python_interpreter=${VENV}/bin/python3"
}

# ---------------------------------------------------------------------------
# render_globals — Print the globals.yml of the deployment. MariaDB,
# Memcached, HAProxy, keepalived and ProxySQL stay at their defaults, which
# are on. RabbitMQ is off: Keystone alone sends no notifications. Fluentd adds
# 220 MB and nothing the migration touches. The container runs no time
# daemon, so the NTP precheck is off.
# ---------------------------------------------------------------------------
render_globals() {
  cat <<EOF
---
kolla_base_distro: "ubuntu"
openstack_release: "2026.1"
network_interface: "${INTERFACE}"
kolla_internal_vip_address: "${VIP}"
enable_openstack_core: "no"
enable_keystone: "yes"
enable_rabbitmq: "no"
enable_fluentd: "no"
prechecks_enable_host_ntp_checks: "no"
EOF
}

# ---------------------------------------------------------------------------
# docker_disk — Print "<used KiB><TAB><free KiB>" of the filesystem under the
# runner's Docker data root.
# ---------------------------------------------------------------------------
docker_disk() {
  local data_root out
  data_root="$(docker info --format '{{.DockerRootDir}}')"
  out="$(df -Pk "${data_root}")"
  awk 'NR == 2 && $3 ~ /^[0-9]+$/ && $4 ~ /^[0-9]+$/ { print $3 "\t" $4; found = 1 } END { exit !found }' <<<"${out}"
}

# ---------------------------------------------------------------------------
# disk_row <point> — Append a disk.tsv row, or warn when df cannot measure.
# ---------------------------------------------------------------------------
disk_row() {
  local row
  if row="$(docker_disk 2>/dev/null)"; then
    printf '%s\t%s\n' "$1" "${row}" >>"${KOLLA_OUT}/disk.tsv"
  else
    echo "::warning::hack/ci-kolla-deploy.sh: the disk use at $1 could not be measured" >&2
  fi
}

# ---------------------------------------------------------------------------
# guarded <command…> — Run the command in a subshell with errexit on and set
# GUARDED_RC to its status. Bash runs a function called in a condition (if,
# ||, &&) without errexit, a subshell inside it included, so a phase checked
# that way would carry on past a failed command. Call this plainly.
# ---------------------------------------------------------------------------
GUARDED_RC=0
guarded() {
  set +e
  (
    set -e
    "$@"
  )
  GUARDED_RC=$?
  set -e
}

# ---------------------------------------------------------------------------
# record_phase <phase> <command…> — Run one phase. A measuring run appends
# its seconds, or `failed`, to timings.tsv. An interrupted run writes a
# failed phase to interrupt.txt. A failed phase exits 1.
# ---------------------------------------------------------------------------
record_phase() {
  local phase="$1" start
  shift
  log "Phase ${phase}"
  start="$(date +%s)"
  guarded "$@"
  if ((GUARDED_RC != 0)); then
    if measuring; then
      printf '%s\tfailed\n' "${phase}" >>"${KOLLA_OUT}/timings.tsv"
    else
      echo "${phase} failed (exit ${GUARDED_RC}) before ${KOLLA_INTERRUPT_AT_CONTAINER}" >"${KOLLA_OUT}/interrupt.txt"
    fi
    fail "phase ${phase} failed (exit ${GUARDED_RC})"
  fi
  if measuring; then
    printf '%s\t%s\n' "${phase}" "$(($(date +%s) - start))" >>"${KOLLA_OUT}/timings.tsv"
  fi
}

# ---------------------------------------------------------------------------
# prepare_target — Create the network, the image, the volume and the
# container brownfield-kolla-host, wait for its Docker, and connect the kind
# node.
# ---------------------------------------------------------------------------
prepare_target() {
  local tries=0
  log "docker network create ${KOLLA_NETWORK} (198.18.0.0/24)"
  docker network create --label "${KOLLA_LABEL}" --subnet 198.18.0.0/24 \
    --ip-range 198.18.0.0/25 "${KOLLA_NETWORK}" >/dev/null

  # iputils-ping: Kolla-Ansible's loadbalancer precheck pings the VIP on the
  # target, and ubuntu:24.04 carries no ping. daemon.json turns off the
  # containerd image store, the default of the docker.io the image installs:
  # it unpacks layers under /var/lib/containerd, on the container's overlayfs,
  # which refuses the whiteout files in Kolla's images. The overlay2 store,
  # which the runner's Docker uses too, keeps them on the volume below.
  # The base image has no CA bundle, and snapshot.ubuntu.com serves HTTPS
  # alone: the stage certs takes one from the current archive, and the image
  # replaces it with the ca-certificates of the snapshot. apt checks every
  # package against the archive's signature either way.
  log "docker build ${KOLLA_TARGET_IMAGE} from ${BASE_IMAGE}, packages of snapshot ${APT_SNAPSHOT}"
  docker build --label "${KOLLA_LABEL}" --build-arg "BASE_IMAGE=${BASE_IMAGE}" \
    --build-arg "APT_SNAPSHOT=${APT_SNAPSHOT}" -t "${KOLLA_TARGET_IMAGE}" - <<'DOCKERFILE'
ARG BASE_IMAGE
FROM ${BASE_IMAGE} AS certs
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates

FROM ${BASE_IMAGE}
ARG APT_SNAPSHOT
ENV container=docker
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
RUN apt-get update --snapshot "${APT_SNAPSHOT}" \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      --snapshot "${APT_SNAPSHOT}" \
      systemd systemd-sysv dbus docker.io python3-venv python3-docker \
      python3-dbus sudo iproute2 iputils-ping kmod git tzdata ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /etc/docker \
 && echo '{"features": {"containerd-snapshotter": false}}' >/etc/docker/daemon.json
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
DOCKERFILE

  docker volume create --label "${KOLLA_LABEL}" "${KOLLA_VOLUME}" >/dev/null
  log "docker run ${KOLLA_TARGET} (privileged, ${API_ADDRESS})"
  docker run -d --name "${KOLLA_TARGET}" --hostname "${KOLLA_TARGET}" \
    --label "${KOLLA_LABEL}" --privileged \
    --network "${KOLLA_NETWORK}" --ip "${API_ADDRESS}" \
    -v "${KOLLA_VOLUME}:/var/lib/docker" -v /lib/modules:/lib/modules:ro \
    --tmpfs /run --tmpfs /run/lock \
    "${KOLLA_TARGET_IMAGE}" /sbin/init >/dev/null

  until docker exec "${KOLLA_TARGET}" docker info >/dev/null 2>&1; do
    tries=$((tries + 1))
    if ((tries >= TARGET_DOCKER_TRIES)); then
      fail "the Docker daemon in ${KOLLA_TARGET} did not answer within $((TARGET_DOCKER_TRIES * POLL_SECONDS)) seconds"
    fi
    sleep "${POLL_SECONDS}"
  done

  # kolla_toolbox binds /run/:/run/:shared, which Docker refuses unless /run
  # is on a shared mount. systemd makes / shared only outside a container,
  # and bootstrap-servers, whose MountFlags=shared drop-in for docker.service
  # would cover it, never runs.
  log "mount --make-rshared / in ${KOLLA_TARGET}"
  docker exec "${KOLLA_TARGET}" mount --make-rshared /

  log "docker network connect ${KOLLA_NETWORK} ${KIND_CLUSTER}-control-plane"
  docker network connect "${KOLLA_NETWORK}" "${KIND_CLUSTER}-control-plane" ||
    fail "the kind node ${KIND_CLUSTER}-control-plane cannot join ${KOLLA_NETWORK}"
}

# ---------------------------------------------------------------------------
# write_target_env — Write $KOLLA_WORK/target.env for the probes, mode 600.
# ---------------------------------------------------------------------------
write_target_env() {
  local password
  password="$(target_exec sed -n 's/^keystone_admin_password:[[:space:]]*//p' "${CONFIG_DIR}/passwords.yml")"
  [[ -n "${password}" ]] || fail "passwords.yml holds no keystone_admin_password"
  echo "::add-mask::${password}"
  (
    umask 077
    printf 'KOLLA_API_ADDRESS=%s\nKOLLA_VIP=%s\nKOLLA_ADMIN_PASSWORD=%s\n' \
      "${API_ADDRESS}" "${VIP}" "${password}" >"${KOLLA_WORK}/target.env"
  )
}

# ---------------------------------------------------------------------------
# install_kolla_ansible — Install Kolla-Ansible and its collections on the
# target from the pin files, write globals.yml and passwords.yml, and
# target.env.
# ---------------------------------------------------------------------------
install_kolla_ansible() {
  target_exec python3 -m venv --system-site-packages "${VENV}"
  target_exec mkdir -p "${PIN_DIR}" "${CONFIG_DIR}"
  docker cp "${CONSTRAINTS_FILE}" "${KOLLA_TARGET}:${PIN_DIR}/constraints.txt"
  docker cp "${COLLECTIONS_FILE}" "${KOLLA_TARGET}:${PIN_DIR}/collections.yml"
  target_exec "${VENV}/bin/pip" install --quiet --constraint "${PIN_DIR}/constraints.txt" \
    "kolla-ansible @ git+${KOLLA_ANSIBLE_URL}@${KOLLA_ANSIBLE_REF}" docker
  venv_run ansible-galaxy collection install --requirements-file "${PIN_DIR}/collections.yml"
  render_globals >"${KOLLA_WORK}/globals.yml"
  docker cp "${KOLLA_WORK}/globals.yml" "${KOLLA_TARGET}:${CONFIG_DIR}/globals.yml"
  target_exec cp "${VENV}/share/kolla-ansible/etc_examples/kolla/passwords.yml" "${CONFIG_DIR}/passwords.yml"
  target_exec "${VENV}/bin/kolla-genpwd" -p "${CONFIG_DIR}/passwords.yml"
  write_target_env
}

# ---------------------------------------------------------------------------
# run_sequence — Everything after prepare-target, for the interrupt.
# ---------------------------------------------------------------------------
run_sequence() {
  install_kolla_ansible
  kolla_cmd prechecks --use-test-images
  kolla_cmd pull
  kolla_cmd deploy
  kolla_cmd post-deploy
}

# ---------------------------------------------------------------------------
# interrupt_at <container> — Run the sequence in a process group of its own,
# KILL the group once the target's Docker holds the container, and record it.
# A poll that fails, before the target's Docker answers, counts as "not yet".
# ---------------------------------------------------------------------------
interrupt_at() {
  local name="$1" start pid rc=0 found line
  start="$(date +%s)"
  set -m
  run_sequence &
  pid=$!
  set +m
  log "Interrupting at the container ${name} (sequence in process group ${pid})"
  while :; do
    found="$(target_docker ps -a --filter "name=^${name}\$" --format '{{.Names}}' 2>/dev/null || true)"
    if grep -qxF -- "${name}" <<<"${found}"; then
      kill -KILL -- "-${pid}" 2>/dev/null || true
      wait "${pid}" 2>/dev/null || true
      line="interrupted at ${name} after $(($(date +%s) - start))s"
      echo "${line}"
      echo "${line}" >"${KOLLA_OUT}/interrupt.txt"
      return 0
    fi
    if ! kill -0 "${pid}" 2>/dev/null; then
      wait "${pid}" 2>/dev/null || rc=$?
      echo "sequence ended (exit ${rc}) before ${name} after $(($(date +%s) - start))s" >"${KOLLA_OUT}/interrupt.txt"
      fail "the sequence ended (exit ${rc}) before a container ${name} appeared"
    fi
    sleep "${POLL_SECONDS}"
  done
}

# ---------------------------------------------------------------------------
# write_env_txt — The runner's facts and the pins, before the target exists.
# ---------------------------------------------------------------------------
write_env_txt() {
  local os_release=unknown kvm=absent virt_flags=0 cpuinfo
  if [[ -r "$(root_path /etc/os-release)" ]]; then
    os_release="$(sed -n 's/^PRETTY_NAME="\{0,1\}\([^"]*\)"\{0,1\}$/\1/p' "$(root_path /etc/os-release)")"
  fi
  if [[ -e "$(root_path /dev/kvm)" ]]; then
    kvm=present
  fi
  cpuinfo="$(root_path /proc/cpuinfo)"
  if [[ -r "${cpuinfo}" ]]; then
    virt_flags="$(grep -cwE 'vmx|svm' "${cpuinfo}" || true)"
  fi
  {
    echo "runner=${RUNNER_NAME:-unknown}"
    echo "os_release=${os_release:-unknown}"
    echo "kernel=$(uname -r)"
    echo "kvm_device=${kvm}"
    echo "cpu_virt_flags=${virt_flags}"
    echo "kolla_ansible_ref=${KOLLA_ANSIBLE_REF}"
    echo "base_image=${BASE_IMAGE}"
    echo "apt_snapshot=${APT_SNAPSHOT}"
    echo "github_sha=${GITHUB_SHA:-unknown}"
    echo "github_run_id=${GITHUB_RUN_ID:-unknown}"
  } >"${KOLLA_OUT}/env.txt"
}

# ---------------------------------------------------------------------------
# append_target_facts — The target's facts, once the target is prepared.
# ---------------------------------------------------------------------------
append_target_facts() {
  local python
  python="$(or_unknown target_exec python3 --version)"
  {
    echo "docker_version=$(or_unknown target_docker version --format '{{.Server.Version}}')"
    echo "python_version=${python#Python }"
  } >>"${KOLLA_OUT}/env.txt"
}

# The measurements after deploy, through the target's Docker and limited to
# Kolla's objects.
kolla_container_names() {
  target_docker ps --filter label=kolla_version --format '{{.Names}}' | sort
}

images_tsv() {
  local out
  out="$(target_docker image ls --digests --format '{{.Repository}}\t{{.Tag}}\t{{.Digest}}\t{{.Size}}')"
  awk -F '\t' -v prefix="${KOLLA_IMAGE_PREFIX}" 'index($1, prefix) == 1' <<<"${out}"
}

volumes_tsv() {
  local names usage
  names="$(target_docker volume ls -q --filter label=kolla_managed=true)"
  usage="$(target_docker system df -v)"
  awk -v names="${names}" '
    BEGIN { n = split(names, list, "\n"); for (i = 1; i <= n; i++) want[list[i]] = 1 }
    /^Local Volumes space usage/ { section = 1; next }
    section && /^VOLUME NAME/ { header = 1; next }
    header && NF == 0 { exit }
    header && ($1 in want) { print $1 "\t" $NF }
  ' <<<"${usage}"
}

memory_tsv() {
  local names
  names="$(kolla_container_names)"
  [[ -n "${names}" ]] || return 0
  # shellcheck disable=SC2086 # word splitting is how the names are passed
  target_docker stats --no-stream --format '{{.Name}}\t{{.MemUsage}}\t{{.CPUPerc}}' ${names}
}

# ---------------------------------------------------------------------------
# measure <file> <function> — Write what the function prints into the file of
# KOLLA_OUT, or warn and leave the file out when it fails. Called plainly,
# for the reason guarded gives.
# ---------------------------------------------------------------------------
measure() {
  guarded "$2" >"${KOLLA_OUT}/$1"
  if ((GUARDED_RC != 0)); then
    rm -f "${KOLLA_OUT}/$1"
    echo "::warning::hack/ci-kolla-deploy.sh: $1 could not be measured" >&2
  fi
}

write_measurements() {
  measure images.tsv images_tsv
  measure volumes.tsv volumes_tsv
  measure memory.tsv memory_tsv
  measure containers.txt kolla_container_names
}

main() {
  [[ "$#" -eq 0 ]] || usage_error "no argument expected, got '$1'; usage: hack/ci-kolla-deploy.sh"
  if [[ -n "${KOLLA_INTERRUPT_AT_CONTAINER}" && ! "${KOLLA_INTERRUPT_AT_CONTAINER}" =~ ^[A-Za-z0-9_.-]+$ ]]; then
    usage_error "KOLLA_INTERRUPT_AT_CONTAINER must be a container name, got '${KOLLA_INTERRUPT_AT_CONTAINER}'"
  fi

  mkdir -p "${KOLLA_OUT}" "${KOLLA_WORK}"
  chmod 700 "${KOLLA_WORK}"
  if measuring; then
    : >"${KOLLA_OUT}/timings.tsv"
    : >"${KOLLA_OUT}/disk.tsv"
    write_env_txt
    disk_row start
  fi

  record_phase prepare-target prepare_target
  if ! measuring; then
    interrupt_at "${KOLLA_INTERRUPT_AT_CONTAINER}"
    exit 0
  fi
  append_target_facts

  record_phase install-kolla-ansible install_kolla_ansible
  record_phase prechecks kolla_cmd prechecks --use-test-images
  record_phase pull kolla_cmd pull
  disk_row after-pull
  record_phase deploy kolla_cmd deploy
  disk_row after-deploy
  write_measurements
  record_phase post-deploy kolla_cmd post-deploy
  log "Kolla-Ansible deployed: Keystone at http://${VIP}:5000/v3"
}

main "$@"
