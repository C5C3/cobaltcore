#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the E2E_COVERAGE knob of hack/ci-deploy-operator.sh with a stubbed
# PATH (helm, kubectl, kind, docker):
#   - E2E_COVERAGE=true creates the counter directory on every node kind lists
#     and passes the hostPath volume, its mount and GOCOVERDIR to helm;
#   - unset or false passes none of them and never calls docker;
#   - an invalid value, a chart without extraVolumes, a cluster without nodes
#     and a failing docker exec each exit 1 with an ::error:: line before
#     helm runs;
#   - e2e-operator, e2e-chaos and tempest set E2E_COVERAGE=true, and no other
#     job sets it.
#
# Follows tests/unit/hack/ci_deploy_operator_replicas.bats.
#
# Usage: bin/bats tests/unit/hack/ci_deploy_operator_coverage.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DEPLOY_SH="$PROJECT_ROOT/hack/ci-deploy-operator.sh"
CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# helm and docker succeed; docker exits $DOCKER_EXIT if set. kubectl fails `get
# mutatingwebhookconfigurations` so the deploy script skips the webhook
# readiness wait, and succeeds otherwise. kind prints $KIND_NODES, one node
# per line.
make_stubs() {
  stub_on helm '*'
  stub_on kubectl '*'
  stub_on kubectl 'get mutatingwebhookconfigurations *' --rc 1

  stub_script kind <<'STUB'
if [ -n "${KIND_NODES:-}" ]; then
  printf '%s\n' $KIND_NODES
fi
exit 0
STUB

  stub_script docker <<'STUB'
exit "${DOCKER_EXIT:-0}"
STUB
}

# make_chart <dir> [with-extra-volumes]
# A minimal stub chart with a crds/ directory and a values.schema.json that
# names extraVolumes only when asked to.
make_chart() {
  local dir="$1" extra="${2:-}"
  mkdir -p "$dir/crds"
  printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n' \
    >"$dir/crds/dummy.yaml"
  if [ -n "$extra" ]; then
    echo '{"properties": {"extraVolumes": {}, "extraVolumeMounts": {}}}' >"$dir/values.schema.json"
  else
    echo '{"properties": {"extraEnv": {}}}' >"$dir/values.schema.json"
  fi
}

# run_deploy <tmp>
# Runs the deploy script against the stubs and the stub chart in <tmp>.
# E2E_COVERAGE, KIND_NODES and DOCKER_EXIT are inherited from the caller.
run_deploy() {
  local tmp="$1"
  (
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    export OPERATOR="keystone"
    export IMAGE_REPO="ghcr.io/c5c3/keystone-operator"
    export CHART_DIR="$tmp/chart"
    unset KIND_CLUSTER
    bash "$DEPLOY_SH"
  ) 2>&1
}

# new_tmp [with-extra-volumes]
# Starts a case: drops the stubs and the calls of the case before, makes the
# stubs, and sets tmp to a new directory that holds the stub chart.
new_tmp() {
  rm -rf "$BATS_TEST_TMPDIR/stubs"
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs
  make_chart "$tmp/chart" "${1:-}"
}

# shellcheck disable=SC2016 # the node shell's $1, as the docker stub logs it
MKDIR_LINE='sh -c mkdir -p "$1" && chmod 1777 "$1" _ /var/lib/cobaltcore-coverage/keystone'

# ---------------------------------------------------------------------------
# Test 1: E2E_COVERAGE=true prepares every node and passes the three values
# ---------------------------------------------------------------------------
@test "E2E_COVERAGE=true creates the node directory and mounts it with GOCOVERDIR" {
  local tmp
  new_tmp with-extra-volumes

  E2E_COVERAGE=true KIND_NODES="cobaltcore-control-plane cobaltcore-worker" run run_deploy "$tmp"

  assert_eq "deploy exits 0" "0" "$status"
  assert_contains "the banner echoes the value" "$output" "E2E coverage        : true"
  assert_file_contains_fixed "kind lists the nodes of the default cluster" "$STUB_DIR/calls.log" \
    "kind get nodes --name cobaltcore"
  assert_eq "docker exec runs once per node" \
    "docker exec cobaltcore-control-plane ${MKDIR_LINE}
docker exec cobaltcore-worker ${MKDIR_LINE}" "$(stub_calls_matching '^docker ')"
  assert_file_contains_fixed "helm gets the hostPath volume of the operator's directory" "$STUB_DIR/calls/helm" \
    '--set-json extraVolumes=[{"name":"coverage","hostPath":{"path":"/var/lib/cobaltcore-coverage/keystone","type":"Directory"}}]'
  assert_file_contains_fixed "helm gets the mount at /coverage" "$STUB_DIR/calls/helm" \
    '--set-json extraVolumeMounts=[{"name":"coverage","mountPath":"/coverage"}]'
  assert_file_contains_fixed "helm gets GOCOVERDIR=/coverage" "$STUB_DIR/calls/helm" \
    '--set-json extraEnv=[{"name":"GOCOVERDIR","value":"/coverage"}]'
  assert_file_matches "helm install runs" "$STUB_DIR/calls.log" "helm install"
}

# ---------------------------------------------------------------------------
# Test 2: unset and false pass nothing and never call docker
# ---------------------------------------------------------------------------
@test "coverage off" {
  local value
  for value in UNSET false; do
    echo "Test: E2E_COVERAGE ${value} adds no coverage value"
    local tmp
    new_tmp with-extra-volumes

    if [ "$value" = "UNSET" ]; then
      unset E2E_COVERAGE
      KIND_NODES=cobaltcore-control-plane run run_deploy "$tmp"
    else
      E2E_COVERAGE="$value" KIND_NODES=cobaltcore-control-plane run run_deploy "$tmp"
    fi

    assert_eq "deploy exits 0" "0" "$status"
    assert_contains "the banner says false" "$output" "E2E coverage        : false"
    assert_file_matches "helm install runs" "$STUB_DIR/calls.log" "helm install"
    assert_file_not_matches "helm gets no extraVolumes" "$STUB_DIR/calls.log" "extraVolumes"
    assert_file_not_matches "helm gets no extraVolumeMounts" "$STUB_DIR/calls.log" "extraVolumeMounts"
    assert_file_not_matches "helm gets no extraEnv" "$STUB_DIR/calls.log" "extraEnv"
    assert_eq "docker is never called" "" "$(stub_calls docker)"
  done
}

# ---------------------------------------------------------------------------
# Test 3: a value other than true or false exits 1 before any apply
# ---------------------------------------------------------------------------
@test "E2E_COVERAGE=yes is rejected" {
  local tmp
  new_tmp with-extra-volumes

  E2E_COVERAGE=yes KIND_NODES=cobaltcore-control-plane run run_deploy "$tmp"

  assert_eq "deploy exits 1" "1" "$status"
  assert_contains "the ::error:: line names the value" "$output" \
    "::error::E2E_COVERAGE='yes' is not true or false"
  assert_eq "kubectl is never called" "" "$(stub_calls kubectl)"
  assert_eq "helm is never called" "" "$(stub_calls helm)"
  assert_eq "docker is never called" "" "$(stub_calls docker)"
}

# ---------------------------------------------------------------------------
# Test 4: a chart without extraVolumes exits 1 before the CRDs are applied
# ---------------------------------------------------------------------------
@test "E2E_COVERAGE=true refuses a chart without extraVolumes" {
  local tmp
  new_tmp

  E2E_COVERAGE=true KIND_NODES=cobaltcore-control-plane run run_deploy "$tmp"

  assert_eq "deploy exits 1" "1" "$status"
  assert_contains "the ::error:: line names the chart" "$output" \
    "::error::E2E_COVERAGE=true needs a chart with extraVolumes (operator-library 0.12.0 or later); $tmp/chart has none"
  assert_file_not_matches "no CRD is applied" "$STUB_DIR/calls.log" "apply"
  assert_eq "helm is never called" "" "$(stub_calls helm)"
  assert_eq "docker is never called" "" "$(stub_calls docker)"
}

# ---------------------------------------------------------------------------
# Test 5: a kind cluster without nodes exits 1 before helm runs
# ---------------------------------------------------------------------------
@test "E2E_COVERAGE=true fails when kind lists no nodes" {
  local tmp
  new_tmp with-extra-volumes

  E2E_COVERAGE=true KIND_NODES="" run run_deploy "$tmp"

  assert_eq "deploy exits 1" "1" "$status"
  assert_contains "the ::error:: line names the cluster" "$output" \
    "::error::E2E_COVERAGE=true but kind cluster cobaltcore has no nodes"
  assert_eq "helm is never called" "" "$(stub_calls helm)"
  assert_file_not_matches "no CRD is applied" "$STUB_DIR/calls.log" "apply"
}

# ---------------------------------------------------------------------------
# Test 6: a failing docker exec exits 1 before helm runs
# ---------------------------------------------------------------------------
@test "E2E_COVERAGE=true fails when the node directory cannot be created" {
  local tmp
  new_tmp with-extra-volumes

  E2E_COVERAGE=true DOCKER_EXIT=1 KIND_NODES="cobaltcore-control-plane cobaltcore-worker" \
    run run_deploy "$tmp"

  assert_eq "deploy exits 1" "1" "$status"
  assert_contains "the ::error:: line names the directory and the node" "$output" \
    "::error::cannot create /var/lib/cobaltcore-coverage/keystone on node cobaltcore-control-plane"
  assert_eq "the second node is not tried" "1" "$(stub_calls docker | grep -c .)"
  assert_eq "helm is never called" "" "$(stub_calls helm)"
}

# ---------------------------------------------------------------------------
# Test 7: the three coverage jobs set E2E_COVERAGE=true, no other job does
# ---------------------------------------------------------------------------
@test "e2e-operator, e2e-chaos and tempest set E2E_COVERAGE to true" {
  require_tool yq
  local job
  for job in e2e-operator e2e-chaos tempest; do
    soft assert_eq "the job-level env of ${job} sets E2E_COVERAGE to true" "true" \
      "$(yq ".jobs[\"${job}\"].env.E2E_COVERAGE" "$(job_workflow "${job}")")"
  done
  # ci.yaml and every workflow it calls, so a job moved into one is still seen.
  assert_eq "no other job sets E2E_COVERAGE" "e2e-chaos,e2e-operator,tempest" \
    "$(ci_workflows | while read -r wf; do
         yq '.jobs | to_entries[] | select(.value.env.E2E_COVERAGE != null or (.value.steps // [] | map(.env.E2E_COVERAGE != null) | any)) | .key' "$wf"
       done | LC_ALL=C sort | paste -sd, -)"
}
