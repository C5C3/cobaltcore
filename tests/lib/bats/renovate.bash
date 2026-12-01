# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The helper of the native bats files that compare a pinned tag and commit
# with the upstream repository, loaded after common.bash:
#
#   load '../../lib/bats/renovate'
#
# Loaded by bats_pin, messaging_topology_operator_source, mod_auth_openidc_pin,
# novnc_pin and rabbitmq_cluster_operator_source, each with the suffix
# _custommanager, under tests/unit/renovate/.
#
# Runs under Bash 3.2, like every native test file.

# ls_remote_tag <repository> <tag>
# Prints what git ls-remote --tags finds for refs/tags/<tag>, bounded by
# timeout(1) when it is installed, drops stderr and returns the status of the
# command. An unknown tag prints nothing and returns 0. An unreachable
# repository prints nothing and returns another status: the one of git, or
# 124 from timeout.
ls_remote_tag() {
  if command -v timeout >/dev/null 2>&1; then
    timeout 30 git ls-remote --tags "$1" "refs/tags/$2" 2>/dev/null
  else
    git ls-remote --tags "$1" "refs/tags/$2" 2>/dev/null
  fi
}
