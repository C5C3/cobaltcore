#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the brownfield Kolla job (#1951): the called workflow
# .github/workflows/ci-e2e-brownfield-kolla.yaml and its caller in
# .github/workflows/ci.yaml.
#   - the called workflow: workflow_call with the input image-map, top-level
#     permissions of contents: read and packages: read, the env of the
#     External-mode workflow, and one job e2e-brownfield-kolla on self-hosted
#     with a 90-minute wall, continue-on-error: true and an absolute
#     KOLLA_OUT;
#   - its 20 steps in order, steps 1 to 13 under no if: and steps 14 to 20
#     under always(), the action pins of the External-mode workflow, and what
#     each step runs; the Kolla-Ansible deployment after the kind cluster;
#   - every hack/ script a step runs is executable;
#   - the caller: the needs, the if and the permissions of e2e-chaos-random,
#     read on its own output of the changes job, the called workflow with the
#     image map, and cleanup-e2e-tags waiting for it;
#   - job report-nightly-brownfield-kolla: after changes, build-e2e-images and
#     e2e-brownfield-kolla, only on a scheduled run, on ubuntu-latest with a
#     10-minute wall, contents: read, issues: write and actions: read, the
#     record downloaded without failing the job, and the six inputs of
#     hack/ci-report-nightly-brownfield-kolla.sh;
#   - neither half of e2e-brownfield-kolla holds a write permission;
#   - neither half carries a name: of its own, so the jobs listing names the
#     job "e2e-brownfield-kolla / e2e-brownfield-kolla", the name the
#     reporter reads and the chaos budget leaves out;
#   - a copy that deploys Kolla-Ansible before the kind cluster, a copy whose
#     caller reads the output of e2e-chaos-random, a copy whose
#     e2e-brownfield-kolla job grants issues: write and a copy whose called
#     job carries a name: fail the checks.
#
# The resolver's flag is pinned by
# tests/unit/hack/ci_resolve_changes_brownfield_kolla.bats, the suite by
# brownfield_kolla_suite.bats, the load by brownfield_kolla_load.bats, the
# reporter by tests/unit/hack/ci_report_nightly_brownfield_kolla.bats, and
# the two holders of issues: write in ci.yaml by nightly_chaos_wiring.bats.
#
# Usage: bin/bats tests/unit/ci/brownfield_kolla_workflow.bats

load '../../lib/bats/common'

WORKFLOW="$PROJECT_ROOT/.github/workflows/ci.yaml"
KOLLA_WORKFLOW="$PROJECT_ROOT/.github/workflows/ci-e2e-brownfield-kolla.yaml"
EXTERNAL_WORKFLOW="$PROJECT_ROOT/.github/workflows/ci-e2e-external-keystone.yaml"
# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh
CI_YAML="$WORKFLOW"

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

JOB="e2e-brownfield-kolla"
REPORT_JOB="report-nightly-brownfield-kolla"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
  if [ ! -f "$KOLLA_WORKFLOW" ]; then
    fail "$KOLLA_WORKFLOW is missing"
  fi
  # The scratch copies of ci.yaml below call the workflows the real file
  # calls, so job_block finds those beside them.
  while IFS= read -r called; do
    cp "$called" "$TMP_DIR/"
  done < <(CI_YAML="$WORKFLOW" ci_workflows | tail -n +2)
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# step_heads <file> <job> — Echo each step of the job in order: the name of a
# named step, the action without its pin of an unnamed `- uses:` step.
step_heads() {
  CI_YAML="$1" job_block "$2" | sed -n -e 's/^      - name: //p' -e 's/^      - uses: \([^@]*\)@.*/\1/p'
}

# step_conditions <file> <job> — Echo `<head>|<if>` for each step of the job
# in order, with an empty <if> for a step that runs under none.
step_conditions() {
  CI_YAML="$1" job_block "$2" | awk '
    function flush() { if (head != "") print head "|" cond }
    /^      - name: / { flush(); head = substr($0, 15); cond = ""; next }
    /^      - uses: / { flush(); head = substr($0, 15); sub(/@.*/, "", head); cond = ""; next }
    /^        if: / { cond = substr($0, 13) }
    END { flush() }
  '
}

# step_line <file> <job> <step> — Echo the line number of the step's head
# within the job, or nothing when the job has no such step.
step_line() {
  step_heads "$1" "$2" | grep -nxF -- "$3" | cut -d: -f1 | sed -n 1p
}

# step_env <file> <job> <step> — Echo the entries of the step's env block.
step_env() {
  CI_YAML="$1" job_step "$2" "$3" | awk '
    /^        env:$/ { in_env = 1; next }
    in_env && /^          / { print; next }
    in_env { exit }
  '
}

# top_level_permissions <file> — Echo the entries of the workflow's
# permissions block.
top_level_permissions() {
  awk '/^permissions:$/ { p = 1; next } p && /^[^ ]/ { exit } p' "$1"
}

# top_level_env <file> — Echo the entries of the workflow's env block.
top_level_env() {
  awk '/^env:$/ { p = 1; next } p && /^[^ ]/ { exit } p && /^  [A-Z]/' "$1"
}

# permissions_of <file> <job> — Echo the entries of the job's permissions
# block, from the part of the job ci.yaml holds.
permissions_of() {
  CI_YAML="$1" job_caller "$2" |
    awk '/^    permissions:$/ { p = 1; next } p && /^      [a-z]/ { print; next } p { exit }'
}

# caller_gate <file> <job> — Echo the needs line and the if block of the job,
# as ci.yaml holds them.
caller_gate() {
  CI_YAML="$1" job_caller "$2" | awk '
    /^    needs:/ { print; next }
    /^    if: \|$/ { in_if = 1; print; next }
    in_if && /^      / { print; next }
    in_if { in_if = 0 }
  '
}

# hack_scripts <file> <job> — Echo every hack/ script a run: of the job's
# steps calls, once each.
hack_scripts() {
  CI_YAML="$1" job_block "$2" |
    awk '
      /^        run: \|$/ { in_run = 1; next }
      /^        run: / { print substr($0, 14); next }
      in_run && /^          / { print; next }
      { in_run = 0 }
    ' | grep -oE '(^|[^./[:alnum:]_-])hack/[[:alnum:]_.-]+\.sh' | sed 's|^[^h]*||' | sort -u
}

# fails_on <check> <file> — Run the check against <file> on a count of its
# own, quietly, and echo how many of its assertions failed. Every failed
# assertion calls fail once, which counts here instead of ending the test;
# soft runs its check in place, so a failure under it is counted too. Called
# inside $( ), where errexit is off, so every assertion of the check runs.
fails_on() {
  (
    fails="$BATS_TEST_TMPDIR/fails_on.count"
    : >"$fails"
    fail() { echo >>"$fails"; return 1; }
    soft() { "$@"; }
    "$1" "$2" >/dev/null
    wc -l <"$fails" | tr -d ' '
  )
}

# ---------------------------------------------------------------------------
# Checks: each takes the workflow file, so it runs on the real file and on
# the scratch copies below.
# ---------------------------------------------------------------------------

check_called_workflow() {
  local wf="$1" job
  assert_file_matches "the workflow is named E2E Brownfield Kolla" "$wf" '^name: E2E Brownfield Kolla$'
  assert_eq "it runs on workflow_call alone" "workflow_call" "$(workflow_triggers "$wf")"
  assert_eq "its one input is image-map" "      image-map:" \
    "$(awk '/^    inputs:$/ { p = 1; next } p && /^([^ ]|  [^ ])/ { exit } p && /^      [a-z]/' "$wf")"
  assert_eq "a required string" "        type: string
        required: true" \
    "$(awk '/^      image-map:$/ { p = 1; next } p && /^([^ ]|      [a-z])/ { exit } p && /^        (type|required):/' "$wf")"
  assert_eq "the top-level permissions are contents: read and packages: read" \
    "  contents: read
  packages: read" "$(top_level_permissions "$wf")"
  assert_eq "the env is the one of the External-mode workflow" \
    "$(top_level_env "$EXTERNAL_WORKFLOW")" "$(top_level_env "$wf")"
  assert_eq "it pins no KIND_VERSION of its own" "" "$(workflow_kind_pin "$wf")"

  assert_eq "its one job is $JOB" "$JOB" "$(CI_YAML="$wf" job_names | paste -sd' ' -)"
  job="$(CI_YAML="$wf" job_block "$JOB")"
  assert_contains "it runs on self-hosted" "$job" "    runs-on: self-hosted"
  assert_contains "its wall is 90 minutes" "$job" "    timeout-minutes: 90"
  assert_contains "it does not gate the run" "$job" "    continue-on-error: true"
  assert_not_contains "it widens no permission of the top level" "$job" "    permissions:"
  assert_contains "KOLLA_OUT is absolute, under the workspace" "$job" \
    '      KOLLA_OUT: ${{ github.workspace }}/_output/brownfield-kolla'
}

check_steps() {
  local wf="$1"
  assert_eq "its 20 steps, in order" \
    "actions/checkout
Create kind cluster
Audit the baseline
Load E2E images
Load images into kind
Secure disk space
Setup E2E infrastructure
Set up Buildx for K-ORC provenance
Deploy K-ORC
Deploy the ControlPlane operators
Deploy Kolla-Ansible
Probe reachability
Run the suite
Dump diagnostic info
Sweep
Audit the runner
Write the record
Upload the record
Upload JUnit report
Delete kind cluster" "$(step_heads "$wf" "$JOB")"
  assert_eq "steps 1 to 13 run under no if:, steps 14 to 20 under always()" \
    "actions/checkout|
Create kind cluster|
Audit the baseline|
Load E2E images|
Load images into kind|
Secure disk space|
Setup E2E infrastructure|
Set up Buildx for K-ORC provenance|
Deploy K-ORC|
Deploy the ControlPlane operators|
Deploy Kolla-Ansible|
Probe reachability|
Run the suite|
Dump diagnostic info|always()
Sweep|always()
Audit the runner|always()
Write the record|always()
Upload the record|always()
Upload JUnit report|always()
Delete kind cluster|always()" "$(step_conditions "$wf" "$JOB")"
  assert_before "Kolla-Ansible is deployed after the kind cluster exists" \
    "$(step_line "$wf" "$JOB" "Create kind cluster")" "$(step_line "$wf" "$JOB" "Deploy Kolla-Ansible")"
}

check_step_bodies() {
  local wf="$1" job step pin image
  job="$(CI_YAML="$wf" job_block "$JOB")"
  while IFS= read -r pin; do
    soft assert_file_contains_fixed "$pin is the pin of the External-mode workflow" \
      "$EXTERNAL_WORKFLOW" "$pin"
  done < <(grep -oE 'uses: [[:alnum:]_.-]+/[[:alnum:]_.-]+@[0-9a-f]{40} # v[0-9.]+' <<<"$job" | sort -u)
  assert_contains "the checkout keeps no credentials" "$job" "          persist-credentials: false"

  step="$(CI_YAML="$wf" job_step "$JOB" "Create kind cluster")"
  assert_contains "the cluster comes from create-kind-cluster" "$step" "uses: ./.github/actions/create-kind-cluster"
  assert_contains "with hack/kind-config.yaml" "$step" "config: hack/kind-config.yaml"
  assert_contains "named KIND_CLUSTER" "$step" 'cluster-name: ${{ env.KIND_CLUSTER }}'

  step="$(CI_YAML="$wf" job_step "$JOB" "Audit the baseline")"
  assert_contains "the baseline audit runs the sweep's audit" "$step" "run: hack/ci-kolla-sweep.sh --audit"

  step="$(CI_YAML="$wf" job_step "$JOB" "Load E2E images")"
  assert_contains "the images come from load-e2e-images" "$step" "uses: ./.github/actions/load-e2e-images"
  assert_contains "through the image map" "$step" 'image-map: ${{ inputs.image-map }}'
  for image in keystone-operator:dev c5c3-operator:dev horizon-operator:dev keystone:2026.1 tempest:2026.1; do
    soft assert_contains "it loads $image" "$step" "            \${{ env.IMAGE_PREFIX }}/$image"
    soft assert_contains "and puts $image into kind" "$(CI_YAML="$wf" job_step "$JOB" "Load images into kind")" \
      "kind load docker-image \"\${IMAGE_PREFIX}/$image\" --name \"\${KIND_CLUSTER}\""
  done
  assert_eq "five images, no more" "5" "$(grep -c '^            \${{ env.IMAGE_PREFIX }}/' <<<"$step" | tr -d ' ')"

  assert_eq "the disk floor is 20 GiB" '          DISK_SPACE_REQUIRED_GIB: "20"' \
    "$(step_env "$wf" "$JOB" "Secure disk space")"
  assert_contains "checked by ci-ensure-disk-space.sh" "$(CI_YAML="$wf" job_step "$JOB" "Secure disk space")" \
    "run: hack/ci-ensure-disk-space.sh"

  step="$(CI_YAML="$wf" job_step "$JOB" "Setup E2E infrastructure")"
  assert_contains "the stack comes from setup-e2e-infra" "$step" "uses: ./.github/actions/setup-e2e-infra"
  assert_eq "with the ControlPlane operators of the external path and no ControlPlane CR" \
    '          WITH_CONTROLPLANE: "true"
          CONTROLPLANE_OPERATORS: external
          WITH_CONTROLPLANE_CR: "false"' "$(step_env "$wf" "$JOB" "Setup E2E infrastructure")"

  assert_contains "Buildx runs on the docker driver" \
    "$(CI_YAML="$wf" job_step "$JOB" "Set up Buildx for K-ORC provenance")" "driver: docker"
  step="$(CI_YAML="$wf" job_step "$JOB" "Deploy K-ORC")"
  assert_contains "K-ORC comes from ci-deploy-korc.sh" "$step" "run: hack/ci-deploy-korc.sh"
  assert_contains "with the job's token" "$step" 'GITHUB_TOKEN: ${{ github.token }}'
  assert_contains "the operators come from the shared action" \
    "$(CI_YAML="$wf" job_step "$JOB" "Deploy the ControlPlane operators")" \
    "uses: ./.github/actions/tests/deploy-keystone-controlplane-operators"
  assert_contains "Kolla-Ansible comes from ci-kolla-deploy.sh" \
    "$(CI_YAML="$wf" job_step "$JOB" "Deploy Kolla-Ansible")" "run: hack/ci-kolla-deploy.sh"
  assert_contains "the probe checks reachability" \
    "$(CI_YAML="$wf" job_step "$JOB" "Probe reachability")" "run: hack/ci-kolla-probe.sh reach"

  step="$(CI_YAML="$wf" job_step "$JOB" "Run the suite")"
  assert_contains "the reports directory exists" "$step" "mkdir -p _output/reports"
  assert_contains "chainsaw runs the suite and keeps its status" "$step" \
    "chainsaw test --config tests/e2e/chainsaw-config.yaml"
  assert_contains "on tests/e2e-brownfield-kolla/" "$step" "tests/e2e-brownfield-kolla/ || rc=\$?"
  assert_contains "the suite row goes into timings.tsv" "$step" \
    "printf 'suite\\t%s\\n' \"\$((\$(date +%s) - start))\" >>\"\${KOLLA_OUT}/timings.tsv\""
  assert_contains "the step ends with chainsaw's status" "$step" 'exit "${rc}"'

  step="$(CI_YAML="$wf" job_step "$JOB" "Dump diagnostic info")"
  assert_contains "the diagnostics come from ci-dump-diagnostics.sh" "$step" "run: hack/ci-dump-diagnostics.sh"
  assert_contains "for the c5c3 operator" "$step" "OPERATOR: c5c3"
  assert_contains "the sweep runs the sweep script" "$(CI_YAML="$wf" job_step "$JOB" "Sweep")" \
    "run: hack/ci-kolla-sweep.sh"
  step="$(CI_YAML="$wf" job_step "$JOB" "Audit the runner")"
  assert_contains "the final audit runs the sweep's audit" "$step" "run: hack/ci-kolla-sweep.sh --audit"
  assert_eq "into audit-final.txt" '          KOLLA_AUDIT_FILE: ${{ env.KOLLA_OUT }}/audit-final.txt' \
    "$(step_env "$wf" "$JOB" "Audit the runner")"
  step="$(CI_YAML="$wf" job_step "$JOB" "Write the record")"
  assert_contains "the record comes from ci-kolla-record.sh" "$step" "hack/ci-kolla-record.sh"
  assert_contains "into the step summary" "$step" 'cat "${KOLLA_OUT}/record.md" >>"$GITHUB_STEP_SUMMARY"'

  step="$(CI_YAML="$wf" job_step "$JOB" "Upload the record")"
  assert_contains "the record is uploaded as e2e-brownfield-kolla-record" "$step" "name: e2e-brownfield-kolla-record"
  assert_contains "with the whole measurement directory" "$step" "path: _output/brownfield-kolla/"
  assert_contains "kept 14 days" "$step" "retention-days: 14"
  step="$(CI_YAML="$wf" job_step "$JOB" "Upload JUnit report")"
  assert_contains "the JUnit report is uploaded as e2e-brownfield-kolla-junit-report" "$step" \
    "name: e2e-brownfield-kolla-junit-report"
  assert_contains "from _output/reports/" "$step" "path: _output/reports/"
  assert_contains "kept 14 days" "$step" "retention-days: 14"
  assert_contains "the cluster goes with ci-delete-kind-cluster.sh" \
    "$(CI_YAML="$wf" job_step "$JOB" "Delete kind cluster")" "run: hack/ci-delete-kind-cluster.sh"
}

check_scripts_executable() {
  local wf="$1" scripts script
  scripts="$(hack_scripts "$wf" "$JOB")"
  assert_eq "the steps run the eight hack/ scripts of the job" \
    "hack/ci-delete-kind-cluster.sh
hack/ci-deploy-korc.sh
hack/ci-dump-diagnostics.sh
hack/ci-ensure-disk-space.sh
hack/ci-kolla-deploy.sh
hack/ci-kolla-probe.sh
hack/ci-kolla-record.sh
hack/ci-kolla-sweep.sh" "$scripts"
  while IFS= read -r script; do
    if [ ! -x "$PROJECT_ROOT/$script" ]; then
      soft fail "$script, which a step of $JOB runs, is not executable"
    fi
  done <<<"$scripts"
}

check_caller() {
  local wf="$1" job
  job="$(CI_YAML="$wf" job_caller "$JOB")"
  assert_eq "it has the needs and the if of e2e-chaos-random, on its own output" \
    "$(caller_gate "$wf" e2e-chaos-random | sed 's/outputs\.e2e-chaos-random /outputs.e2e-brownfield-kolla /')" \
    "$(caller_gate "$wf" "$JOB")"
  assert_contains "it reads its own output of the changes job" "$job" \
    "      needs.changes.outputs.e2e-brownfield-kolla == 'true' &&"
  assert_eq "and the permissions of e2e-chaos-random" \
    "$(permissions_of "$wf" e2e-chaos-random)" "$(permissions_of "$wf" "$JOB")"
  assert_contains "it calls the brownfield Kolla workflow" "$job" \
    "    uses: ./.github/workflows/ci-e2e-brownfield-kolla.yaml"
  assert_contains "with the image map of the image build" "$job" \
    '      image-map: ${{ needs.build-e2e-images.outputs.image-map }}'
  assert_contains "the changes job puts out the flag" "$(CI_YAML="$wf" job_block changes)" \
    '      e2e-brownfield-kolla: ${{ steps.result.outputs.e2e-brownfield-kolla }}'
  assert_contains "cleanup-e2e-tags waits for it" "$(CI_YAML="$wf" job_caller cleanup-e2e-tags)" \
    "e2e-external-keystone, e2e-brownfield-kolla, e2e-multicluster"
}

check_report_job() {
  local wf="$1" job step
  job="$(CI_YAML="$wf" job_block "$REPORT_JOB")"
  assert_contains "it runs after the image build and the job" "$job" \
    "    needs: [changes, build-e2e-images, e2e-brownfield-kolla]"
  assert_eq "on every scheduled run, green or red, and on nothing else" \
    "    if: always() && github.event_name == 'schedule'" \
    "$(grep -E '^    if:' <<<"$job")"
  assert_contains "on ubuntu-latest" "$job" "    runs-on: ubuntu-latest"
  assert_contains "with a 10-minute wall" "$job" "    timeout-minutes: 10"
  assert_eq "it holds contents: read, issues: write and actions: read" \
    "      contents: read
      issues: write
      actions: read" "$(permissions_of "$wf" "$REPORT_JOB")"
  assert_eq "its steps, in order" \
    "actions/checkout
Download the record
Report the night" "$(step_heads "$wf" "$REPORT_JOB")"

  step="$(CI_YAML="$wf" job_step "$REPORT_JOB" "Download the record")"
  assert_not_empty "with a SHA-pinned download-artifact" \
    "$(grep -E '^        uses: actions/download-artifact@[0-9a-f]{40} # v[0-9]' <<<"$step")"
  assert_contains "of the record" "$step" "name: e2e-brownfield-kolla-record"
  assert_contains "into _output/nightly-brownfield-kolla" "$step" "path: _output/nightly-brownfield-kolla"
  assert_contains "a missing record does not stop the report" "$step" "continue-on-error: true"

  assert_contains "the report runs ci-report-nightly-brownfield-kolla.sh" \
    "$(CI_YAML="$wf" job_step "$REPORT_JOB" "Report the night")" \
    "run: hack/ci-report-nightly-brownfield-kolla.sh"
  assert_eq "with the six inputs of the script" \
    '          GH_TOKEN: ${{ github.token }}
          GH_REPO: ${{ github.repository }}
          RUN_ID: ${{ github.run_id }}
          RUN_URL: ${{ github.server_url }}/${{ github.repository }}/actions/runs/${{ github.run_id }}
          REPORT_SHA: ${{ github.sha }}
          SUMMARY_FILE: _output/nightly-brownfield-kolla/record.md' "$(step_env "$wf" "$REPORT_JOB" "Report the night")"
  if [ ! -x "$PROJECT_ROOT/hack/ci-report-nightly-brownfield-kolla.sh" ]; then
    fail "hack/ci-report-nightly-brownfield-kolla.sh, which the report runs, is not executable"
  fi
}

check_writers() {
  local wf="$1"
  assert_eq "the caller of $JOB grants no write" "" \
    "$(permissions_of "$wf" "$JOB" | grep -E ': write$')"
  assert_eq "the called workflow holds no write" "" \
    "$(grep -nE '^ +[a-z-]+: write$' "$(dirname "$wf")/ci-e2e-brownfield-kolla.yaml")"
  assert_contains "the report job holds issues: write" "$(permissions_of "$wf" "$REPORT_JOB")" \
    "      issues: write"
  assert_contains "on a GitHub-hosted runner" "$(CI_YAML="$wf" job_block "$REPORT_JOB")" \
    "    runs-on: ubuntu-latest"
}

# GitHub names a job of a called workflow in the jobs listing
# "<caller> / <called>", each half the job's name: or else its key.
check_listing_name() {
  local wf="$1"
  assert_eq "the caller carries no name: of its own" "" \
    "$(CI_YAML="$wf" job_caller "$JOB" | grep -E '^    name:' || true)"
  assert_eq "the called job carries no name: of its own" "" \
    "$(CI_YAML="$(dirname "$wf")/ci-e2e-brownfield-kolla.yaml" job_block "$JOB" | grep -E '^    name:' || true)"
  assert_file_contains_fixed "the reporter reads the job by its listing name" \
    "$PROJECT_ROOT/hack/ci-report-nightly-brownfield-kolla.sh" "JOB_NAME=\"$JOB / $JOB\""
  assert_file_contains_fixed "the chaos budget leaves out the job by its listing name" \
    "$PROJECT_ROOT/hack/ci-report-nightly-chaos.sh" "BUDGET_EXEMPT_RE='^$JOB / '"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "the called workflow and its steps" {
  check_called_workflow "$KOLLA_WORKFLOW"

  echo "Test: the steps, in order and under their conditions"
  check_steps "$KOLLA_WORKFLOW"
  check_step_bodies "$KOLLA_WORKFLOW"

  echo "Test: every hack/ script a step runs is executable"
  check_scripts_executable "$KOLLA_WORKFLOW"
}

@test "the caller in ci.yaml" {
  check_caller "$WORKFLOW"

  echo "Test: job $REPORT_JOB"
  check_report_job "$WORKFLOW"

  echo "Test: only the report job writes"
  check_writers "$WORKFLOW"

  echo "Test: the jobs listing names the job as the reporter reads it"
  check_listing_name "$WORKFLOW"
}

@test "a copy that deploys Kolla-Ansible before the kind cluster fails" {
  local copy="$TMP_DIR/kolla-first.yaml"
  # Move the step "Deploy Kolla-Ansible" in front of the step "Create kind
  # cluster", with its comment lines if it has any.
  awk '
    /^      - name: Deploy Kolla-Ansible$/ { grab = 1 }
    grab && /^      [-#]/ && !/^      - name: Deploy Kolla-Ansible$/ { grab = 0 }
    grab { moved = moved $0 "\n"; next }
    { lines[++n] = $0 }
    END {
      for (i = 1; i <= n; i++) {
        if (lines[i] ~ /^      # Sweeps the Kolla leftovers/) { printf "%s", moved }
        print lines[i]
      }
    }
  ' "$KOLLA_WORKFLOW" >"$copy"
  assert_before "the copy deploys Kolla-Ansible first" \
    "$(step_line "$copy" "$JOB" "Deploy Kolla-Ansible")" "$(step_line "$copy" "$JOB" "Create kind cluster")"
  assert_eq "the copy keeps the 20 steps" "20" "$(step_heads "$copy" "$JOB" | wc -l | tr -d ' ')"
  assert_eq "the step check fails on it three times" "3" "$(fails_on check_steps "$copy")"
}

@test "a copy whose caller reads the flag of e2e-chaos-random fails" {
  local copy="$TMP_DIR/ci.yaml"
  awk '
    $0 == "  e2e-brownfield-kolla:" { in_job = 1 }
    in_job && /needs\.changes\.outputs\.e2e-brownfield-kolla/ { sub(/e2e-brownfield-kolla/, "e2e-chaos-random"); in_job = 0 }
    { print }
  ' "$WORKFLOW" >"$copy"
  assert_contains "the copy's caller reads the flag of e2e-chaos-random" \
    "$(CI_YAML="$copy" job_caller "$JOB")" "needs.changes.outputs.e2e-chaos-random == 'true'"
  assert_eq "the caller check fails on it twice" "2" "$(fails_on check_caller "$copy")"
}

@test "a copy whose e2e-brownfield-kolla job grants issues: write fails" {
  local copy="$TMP_DIR/ci.yaml"
  awk -v key="  $JOB:" '
    $0 == key { in_job = 1 }
    in_job && $0 == "      packages: read" { print; print "      issues: write"; in_job = 0; next }
    { print }
  ' "$WORKFLOW" >"$copy"
  assert_contains "the copy grants $JOB issues: write" \
    "$(CI_YAML="$copy" job_caller "$JOB")" "      issues: write"
  assert_eq "the writer check fails on it" "1" "$(fails_on check_writers "$copy")"
  assert_eq "and so does the caller check" "1" "$(fails_on check_caller "$copy")"
}

@test "a copy whose called job carries a name: fails" {
  local copy="$TMP_DIR/ci.yaml"
  cp "$WORKFLOW" "$copy"
  awk -v key="  $JOB:" '
    { print }
    $0 == key { print "    name: Brownfield Kolla" }
  ' "$KOLLA_WORKFLOW" >"$TMP_DIR/ci-e2e-brownfield-kolla.yaml"
  assert_contains "the copy's called job carries a name:" \
    "$(CI_YAML="$TMP_DIR/ci-e2e-brownfield-kolla.yaml" job_block "$JOB")" "    name: Brownfield Kolla"
  assert_eq "the listing name check fails on it" "1" "$(fails_on check_listing_name "$copy")"
}
