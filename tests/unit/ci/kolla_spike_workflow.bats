#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the shape of .github/workflows/spike-kolla-keystone.yaml, the
# Kolla-Ansible spike of #1944:
#   - the triggers (workflow_dispatch without inputs, pull_request on the
#     workflow and every hack/ci-kolla-* file, the pin files included),
#     top-level permissions of contents: read alone, KIND_CLUSTER and no kind
#     pin of its own, one concurrency group per ref and no cancellation;
#   - the one job spike: its if: line with the fork clause, self-hosted, a
#     90-minute wall, no permissions of its own, KOLLA_OUT;
#   - its 19 steps in order, every script without an argument but the
#     probe's name, the later probes under !cancelled(), the audit after the
#     interruption whenever its sweep ran, the last five steps under
#     always(), the actions SHA-pinned, the record uploaded for 14 days and
#     the cluster deleted last;
#   - every hack/ script a step runs is executable;
#   - a copy that cancels in progress, a copy whose job runs for a fork and a
#     copy whose paths miss the pin files fail the checks.
#
# Usage: bin/bats tests/unit/ci/kolla_spike_workflow.bats

load '../../lib/bats/common'

WORKFLOW="$PROJECT_ROOT/.github/workflows/spike-kolla-keystone.yaml"
# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh
CI_YAML="$WORKFLOW"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
  if [ ! -f "$WORKFLOW" ]; then
    fail "$WORKFLOW is missing"
  fi
}

SPIKE_IF="    if: github.event.pull_request.head.repo.fork != true"

# ---------------------------------------------------------------------------
# Helpers, as in tests/unit/ci/flux_path_workflow.bats
# ---------------------------------------------------------------------------

# step_heads <file> <job> — Echo each step of the job in order: the name of a
# named step, the action without its pin of an unnamed `- uses:` step.
step_heads() {
  CI_YAML="$1" job_block "$2" | sed -n -e 's/^      - name: //p' -e 's/^      - uses: \([^@]*\)@.*/\1/p'
}

# step_env <file> <job> <step> — Echo the entries of the step's env block.
step_env() {
  CI_YAML="$1" job_step "$2" "$3" | awk '
    /^        env:$/ { in_env = 1; next }
    in_env && /^          / { print; next }
    in_env { exit }
  '
}

# pull_request_block <file> — Echo the body of the pull_request trigger.
pull_request_block() {
  awk '
    /^  pull_request:$/ { in_pr = 1; next }
    in_pr && /^  [^ ]/ { exit }
    in_pr && /^[^ ]/ { exit }
    in_pr { print }
  ' "$1"
}

# dispatch_block <file> — Echo the body of the workflow_dispatch trigger.
dispatch_block() {
  awk '
    /^  workflow_dispatch:$/ { in_wd = 1; next }
    in_wd && /^  [^ ]/ { exit }
    in_wd && /^[^ ]/ { exit }
    in_wd { print }
  ' "$1"
}

# top_level_permissions <file> — Echo the entries of the workflow's
# permissions block.
top_level_permissions() {
  awk '/^permissions:$/ { p = 1; next } p && /^[^ ]/ { exit } p' "$1"
}

# concurrency_block <file> — Echo the entries of the concurrency block.
concurrency_block() {
  awk '/^concurrency:$/ { p = 1; next } p && /^[^ ]/ { exit } p' "$1"
}

# fails_on <check> <file> — Run the check against <file> on counters of its
# own, quietly, and echo how many of its assertions failed. fail, which every
# assertion of tests/lib/bats/common.bash calls when it fails, counts instead
# of reporting. Called in $( ), so errexit is off and the check runs to its
# end.
fails_on() {
  (
    failed="$BATS_TEST_TMPDIR/fails_on.failed"
    : >"$failed"
    fail() {
      [ "$#" -gt 0 ] || cat >/dev/null
      echo x >>"$failed"
      return 1
    }
    "$1" "$2" >/dev/null
    wc -l <"$failed" | tr -d ' '
  )
}

# ---------------------------------------------------------------------------
# Checks: each takes the workflow file, so it runs on the real file and on
# the scratch copies below.
# ---------------------------------------------------------------------------

check_triggers() {
  local wf="$1"
  assert_file_matches "the workflow is named Spike: Kolla-Ansible Keystone" "$wf" \
    '^name: "Spike: Kolla-Ansible Keystone"$'
  assert_eq "the triggers are workflow_dispatch and pull_request" "workflow_dispatch pull_request" \
    "$(awk '/^"on":$/ { p = 1; next } p && /^[^ ]/ { exit } p && /^  [a-z_]+:$/ { gsub(/[ :]/, ""); print }' "$wf" |
      paste -sd' ' -)"
  assert_eq "a dispatch takes no input" "" "$(dispatch_block "$wf")"
  assert_eq "pull_request runs on the workflow and every hack/ci-kolla-* file" \
    "    paths:
      - '.github/workflows/spike-kolla-keystone.yaml'
      - 'hack/ci-kolla-*'" "$(pull_request_block "$wf")"
}

check_top_level() {
  local wf="$1"
  assert_eq "the top-level permissions are contents: read alone" \
    "  contents: read" "$(top_level_permissions "$wf")"
  assert_eq "no job widens a permission" "1" "$(grep -c 'permissions:' "$wf" | tr -d ' ')"
  assert_file_contains_fixed "KIND_CLUSTER is cobaltcore" "$wf" '  KIND_CLUSTER: cobaltcore'
  assert_eq "the workflow pins no KIND_VERSION of its own" "" "$(workflow_kind_pin "$wf")"
}

check_concurrency() {
  local wf="$1"
  assert_eq "one group per ref, and nothing is cancelled" \
    "  group: spike-kolla-keystone-\${{ github.ref }}
  cancel-in-progress: false" "$(concurrency_block "$wf")"
}

check_jobs() {
  local wf="$1" job
  assert_eq "the one job is spike" "spike" "$(CI_YAML="$wf" job_names | paste -sd' ' -)"
  job="$(CI_YAML="$wf" job_block spike)"
  assert_contains "spike does not run for a fork" "$job" "$SPIKE_IF"
  assert_contains "spike runs on self-hosted" "$job" "    runs-on: self-hosted"
  assert_contains "spike has a 90-minute wall" "$job" "    timeout-minutes: 90"
  assert_not_contains "spike widens no permission of the top level" "$job" "    permissions:"
  assert_contains "spike writes into _output/kolla-spike" "$job" "    env:
      KOLLA_OUT: _output/kolla-spike"
}

check_steps() {
  local wf="$1" job step name
  assert_eq "the 19 steps of spike, in order" \
    "actions/checkout
Sweep Kolla leftovers
Audit the baseline
Create kind cluster
Secure disk space
Set up Buildx for K-ORC provenance
Deploy K-ORC
Interrupt a deployment
Sweep the interrupted deployment
Audit after the interruption
Deploy Kolla-Ansible
Probe reachability
Probe RabbitMQ
Probe K-ORC
Sweep
Audit the runner
Write the record
Upload the record
Delete kind cluster" "$(step_heads "$wf" spike)"

  job="$(CI_YAML="$wf" job_block spike)"
  assert_not_empty "checkout is SHA-pinned" \
    "$(grep -E '^      - uses: actions/checkout@[0-9a-f]{40} # v[0-9]' <<<"$job")"
  assert_contains "checkout keeps no credentials" "$job" "          persist-credentials: false"

  step="$(CI_YAML="$wf" job_step spike "Sweep Kolla leftovers")"
  assert_contains "the first sweep runs the sweep" "$step" "        run: hack/ci-kolla-sweep.sh"
  assert_not_contains "under no if:" "$step" "if:"
  step="$(CI_YAML="$wf" job_step spike "Audit the baseline")"
  assert_contains "the baseline audit runs --audit" "$step" "        run: hack/ci-kolla-sweep.sh --audit"

  step="$(CI_YAML="$wf" job_step spike "Create kind cluster")"
  assert_contains "the cluster comes from create-kind-cluster" "$step" \
    "uses: ./.github/actions/create-kind-cluster"
  assert_contains "named KIND_CLUSTER" "$step" 'cluster-name: ${{ env.KIND_CLUSTER }}'
  assert_contains "with hack/kind-config.yaml" "$step" "config: hack/kind-config.yaml"
  assert_not_contains "at the kind of hack/install-test-deps.sh" "$step" 'version:'

  assert_eq "the disk step asks for 20 GiB" '          DISK_SPACE_REQUIRED_GIB: "20"' \
    "$(step_env "$wf" spike "Secure disk space")"
  assert_contains "through ci-ensure-disk-space.sh" \
    "$(CI_YAML="$wf" job_step spike "Secure disk space")" "        run: hack/ci-ensure-disk-space.sh"

  step="$(CI_YAML="$wf" job_step spike "Set up Buildx for K-ORC provenance")"
  assert_not_empty "Buildx is SHA-pinned" \
    "$(grep -E '^        uses: docker/setup-buildx-action@[0-9a-f]{40} # v[0-9]' <<<"$step")"
  assert_contains "with the docker driver" "$step" "          driver: docker"
  assert_eq "K-ORC is cloned with the job's token" '          GITHUB_TOKEN: ${{ github.token }}' \
    "$(step_env "$wf" spike "Deploy K-ORC" | grep -v '^ *#')"
  assert_contains "by ci-deploy-korc.sh" "$(CI_YAML="$wf" job_step spike "Deploy K-ORC")" \
    "        run: hack/ci-deploy-korc.sh"

  assert_eq "the interrupt stops at mariadb" "          KOLLA_INTERRUPT_AT_CONTAINER: mariadb" \
    "$(step_env "$wf" spike "Interrupt a deployment")"
  assert_contains "the interrupt runs the deployment" \
    "$(CI_YAML="$wf" job_step spike "Interrupt a deployment")" "        run: hack/ci-kolla-deploy.sh"
  step="$(CI_YAML="$wf" job_step spike "Sweep the interrupted deployment")"
  assert_contains "the interrupted deployment is swept" "$step" "        run: hack/ci-kolla-sweep.sh"
  assert_contains "by a step with an id" "$step" "        id: sweep-interrupted"
  assert_contains "whose audit runs after a failed sweep too" \
    "$(CI_YAML="$wf" job_step spike "Audit after the interruption")" \
    "        if: \${{ !cancelled() && steps.sweep-interrupted.outcome != 'skipped' }}"
  assert_eq "the audit after the interruption goes to audit-interrupted.txt" \
    '          KOLLA_AUDIT_FILE: ${{ env.KOLLA_OUT }}/audit-interrupted.txt' \
    "$(step_env "$wf" spike "Audit after the interruption")"
  step="$(CI_YAML="$wf" job_step spike "Deploy Kolla-Ansible")"
  assert_contains "the deployment runs the deployment" "$step" "        run: hack/ci-kolla-deploy.sh"
  assert_not_contains "and is not interrupted" "$step" "KOLLA_INTERRUPT_AT_CONTAINER"

  step="$(CI_YAML="$wf" job_step spike "Probe reachability")"
  assert_contains "reach is probed" "$step" "        run: hack/ci-kolla-probe.sh reach"
  assert_not_contains "after a green deployment only" "$step" "if:"
  for name in RabbitMQ K-ORC; do
    step="$(CI_YAML="$wf" job_step spike "Probe $name")"
    assert_contains "$name is probed" "$step" \
      "        run: hack/ci-kolla-probe.sh $(tr '[:upper:]' '[:lower:]' <<<"$name" | tr -d -)"
    assert_contains "a failed probe before $name does not skip it" "$step" '        if: ${{ !cancelled() }}'
  done

  for name in "Sweep" "Audit the runner" "Write the record" "Upload the record" "Delete kind cluster"; do
    assert_contains "$name runs always" "$(CI_YAML="$wf" job_step spike "$name")" "        if: always()"
  done
  assert_contains "the last sweep runs the sweep" \
    "$(CI_YAML="$wf" job_step spike "Sweep")" "        run: hack/ci-kolla-sweep.sh"
  assert_eq "the final audit goes to audit-final.txt" \
    '          KOLLA_AUDIT_FILE: ${{ env.KOLLA_OUT }}/audit-final.txt' \
    "$(step_env "$wf" spike "Audit the runner")"
  assert_contains "the final audit runs --audit" \
    "$(CI_YAML="$wf" job_step spike "Audit the runner")" "        run: hack/ci-kolla-sweep.sh --audit"

  step="$(CI_YAML="$wf" job_step spike "Write the record")"
  assert_contains "the record is written and added to the step summary" "$step" \
    "        run: |
          hack/ci-kolla-record.sh
          cat \"\${KOLLA_OUT}/record.md\" >> \"\$GITHUB_STEP_SUMMARY\""

  step="$(CI_YAML="$wf" job_step spike "Upload the record")"
  assert_not_empty "with a SHA-pinned upload-artifact" \
    "$(grep -E '^        uses: actions/upload-artifact@[0-9a-f]{40} # v[0-9]' <<<"$step")"
  assert_contains "named kolla-spike" "$step" "          name: kolla-spike"
  assert_contains "holding the measurement directory" "$step" "          path: _output/kolla-spike/"
  assert_contains "kept 14 days" "$step" "          retention-days: 14"

  assert_contains "the cluster is deleted by ci-delete-kind-cluster.sh" \
    "$(CI_YAML="$wf" job_step spike "Delete kind cluster")" "        run: hack/ci-delete-kind-cluster.sh"
  assert_eq "and that is the last step" "Delete kind cluster" "$(step_heads "$wf" spike | tail -n 1)"
  assert_eq "every Kolla script but the probe runs without an argument" "" \
    "$(grep -E '^ *(run: )?hack/ci-kolla-(deploy|sweep|record)\.sh ' <<<"$job" | grep -v -- ' --audit$')"
  assert_eq "no run: of the job expands an expression" "" \
    "$(awk '/^        run: / { r = 1; if ($0 ~ /\$\{\{/) print; next } r && /^          / { if ($0 ~ /\$\{\{/) print; next } { r = 0 }' <<<"$job")"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "triggers, permissions, env and concurrency" {
  check_triggers "$WORKFLOW"
  check_top_level "$WORKFLOW"
  check_concurrency "$WORKFLOW"
}

@test "the job spike" {
  check_jobs "$WORKFLOW"
}

@test "the steps of spike" {
  check_steps "$WORKFLOW"
}

@test "every script the workflow runs is executable" {
  # A step runs each script as a command, which needs the executable bit.
  local scripts s
  scripts="$(sed -n -e 's|^ *run: \(hack/[^ ]*\.sh\).*|\1|p' \
    -e 's|^ *\(hack/ci-kolla-[a-z]*\.sh\).*|\1|p' "$WORKFLOW" | sort -u)"
  assert_eq "the four Kolla scripts are among them" \
    "hack/ci-kolla-deploy.sh hack/ci-kolla-probe.sh hack/ci-kolla-record.sh hack/ci-kolla-sweep.sh" \
    "$(grep ci-kolla <<<"$scripts" | paste -sd' ' -)"
  for s in $scripts; do
    [ -x "$PROJECT_ROOT/$s" ] || fail "$s is not executable"
  done
}

@test "a copy that cancels a run in progress fails" {
  local copy="$TMP_DIR/cancel-in-progress.yaml"
  sed 's/^  cancel-in-progress: false$/  cancel-in-progress: true/' "$WORKFLOW" >"$copy"
  assert_contains "the copy cancels in progress" "$(concurrency_block "$copy")" "cancel-in-progress: true"
  assert_gte "the concurrency check fails on it" "$(fails_on check_concurrency "$copy")" 1
}

@test "a copy whose job runs for a fork fails" {
  local copy="$TMP_DIR/fork.yaml"
  sed 's/^    if: github.event.pull_request.head.repo.fork != true$/    if: always()/' "$WORKFLOW" >"$copy"
  assert_not_contains "the copy's job lost the fork clause" "$(CI_YAML="$copy" job_block spike)" "fork != true"
  assert_gte "the job check fails on it" "$(fails_on check_jobs "$copy")" 1
}

@test "a copy whose paths miss the pin files fails" {
  local copy="$TMP_DIR/sh-only.yaml"
  sed "s|^      - 'hack/ci-kolla-\*'\$|      - 'hack/ci-kolla-*.sh'|" "$WORKFLOW" >"$copy"
  assert_contains "the copy's paths name the scripts alone" "$(pull_request_block "$copy")" "'hack/ci-kolla-*.sh'"
  assert_gte "the trigger check fails on it" "$(fails_on check_triggers "$copy")" 1
}

@test "a copy that deploys with an argument fails" {
  local copy="$TMP_DIR/deploy-argument.yaml"
  sed 's|^        run: hack/ci-kolla-deploy.sh$|        run: hack/ci-kolla-deploy.sh container|' "$WORKFLOW" >"$copy"
  assert_contains "the copy deploys with an argument" "$(CI_YAML="$copy" job_block spike)" "hack/ci-kolla-deploy.sh container"
  assert_gte "the step check fails on it" "$(fails_on check_steps "$copy")" 1
}
