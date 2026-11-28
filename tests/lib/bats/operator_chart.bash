# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The helper of the native bats files that run hack/ci-deploy-operator.sh
# against a chart of their own, loaded after common.bash:
#
#   load '../../lib/bats/operator_chart'
#
# Loaded by ci_deploy_operator_replicas, ci_deploy_operator_federation_cidrs,
# ci_deploy_operator_secret_store_grants and ci_deploy_operator_helm_upgrade
# under tests/unit/hack/. It reads no variable.
#
# Runs under Bash 3.2, like every native test file.

# make_chart <dir>
# Creates a chart in <dir> that holds one CRD file, so a run never touches
# the real chart tree.
make_chart() {
  local dir="$1"
  mkdir -p "$dir/crds"
  printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n' \
    >"$dir/crds/dummy.yaml"
}
