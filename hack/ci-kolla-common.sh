#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-common.sh — The names, defaults and helpers that the scripts
# of the brownfield Kolla test bed (#1951) share. hack/ci-kolla-deploy.sh,
# hack/ci-kolla-sweep.sh, hack/ci-kolla-probe.sh and hack/ci-kolla-record.sh
# source it; it runs nothing of its own.
#
# Every Docker object the test bed creates on the runner carries KOLLA_LABEL,
# so the sweep finds what a cancelled job left without reading the job's
# state.

# shellcheck disable=SC2034 # the sourcing scripts read them

# The options every sourcing script already runs under, stated here too, as
# for every hack/ci-*.sh (tests/unit/hack/ci_scripts_conventions.bats).
set -euo pipefail

KOLLA_LABEL="cobaltcore.brownfield-kolla=true"
# The Docker network the target and the kind node share (198.18.0.0/24).
KOLLA_NETWORK="brownfield-kolla"
# The target: a privileged systemd container with a Docker daemon of its own,
# built from KOLLA_TARGET_IMAGE, whose /var/lib/docker is the volume
# KOLLA_VOLUME.
KOLLA_TARGET="brownfield-kolla-host"
KOLLA_TARGET_IMAGE="cobaltcore/brownfield-kolla-host:local"
KOLLA_VOLUME="brownfield-kolla-docker"

# The measurement directory of deploy, probe and record when KOLLA_OUT is
# unset; the sweep measures only when KOLLA_OUT is set.
KOLLA_OUT_DEFAULT="_output/brownfield-kolla"
KOLLA_WORK="${KOLLA_WORK:-${RUNNER_TEMP:-/tmp}/brownfield-kolla}"
KIND_CLUSTER="${KIND_CLUSTER:-cobaltcore}"
# Prefix of every host path the scripts read or remove, for the tests.
KOLLA_HOST_ROOT="${KOLLA_HOST_ROOT:-}"

# ---------------------------------------------------------------------------
# log — Print a timestamped log message (ISO 8601 UTC).
# ---------------------------------------------------------------------------
log() {
  echo "[$(date -u '+%Y-%m-%dT%H:%M:%SZ')] $*"
}

# ---------------------------------------------------------------------------
# root_path <path> — Echo the host path with KOLLA_HOST_ROOT in front.
# ---------------------------------------------------------------------------
root_path() {
  printf '%s%s\n' "${KOLLA_HOST_ROOT}" "$1"
}
