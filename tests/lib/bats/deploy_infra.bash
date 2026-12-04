# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The helper of the native bats files that check the order of statements in
# hack/deploy-infra.sh, loaded after common.bash:
#
#   load '../../lib/bats/deploy_infra'
#
# Loaded by deploy_infra_ceph_flag, deploy_infra_public_gateway and
# deploy_infra_external_cluster under tests/unit/hack/. It reads
# DEPLOY_INFRA_SH, the path of the script.
#
# Runs under Bash 3.2, like every native test file.

# line_of <fixed string>
# Prints the number of the first line of DEPLOY_INFRA_SH that holds the
# string; nothing, with status 0, when no line holds it or the file is
# missing. assert_before of common.bash fails on the empty value.
line_of() {
  grep -nF -- "$1" "$DEPLOY_INFRA_SH" | sed -n 1p | cut -d: -f1
}
