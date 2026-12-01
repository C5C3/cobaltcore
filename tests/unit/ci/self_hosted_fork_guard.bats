#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that no job on a self-hosted runner runs the code of a fork. The
# runners are long-lived hosts with passwordless sudo, and what a job leaves
# behind is still there for the next one, so every job with runs-on:
# self-hosted under .github/workflows/ states the condition that keeps a fork
# off in its own if:, not through a needs chain:
#   - in a workflow triggered by pull_request, the job's if: holds
#     github.event.pull_request.head.repo.fork != true;
#   - a job of a workflow_call workflow is checked in the place of every job
#     that calls it: the fork clause when the calling workflow has
#     pull_request, and
#     github.event.workflow_run.head_repository.full_name == github.repository
#     when it has workflow_run;
#   - a workflow triggered only by schedule, workflow_dispatch or push needs
#     neither (performance.yaml);
#   - any other trigger fails the check until it has a rule here.
#
# The set of jobs comes from the tree, not from a list, so a new self-hosted
# job is checked the day it lands. yq reads the jobs, so a job of any name is
# seen. A job counts as self-hosted when its runs-on: names a runner group,
# names self-hosted, or holds a label that is neither a GitHub-hosted image
# (ubuntu-*, windows-*, macos-*) nor an expression: a custom label reaches a
# self-hosted runner without the word. A runner chosen through an expression
# that does not hold the word (runs-on: ${{ matrix.runner }}) is not seen.
# The check fails on a directory without any self-hosted job and on a
# self-hosted workflow_call workflow that no job calls, either of which would
# otherwise pass on nothing. Each test fails where yq is not mikefarah's,
# because a skipped test would pass the run.
# docs/reference/ci-cd/ci-security.md describes the trust model.
#
# Usage: bin/bats tests/unit/ci/self_hosted_fork_guard.bats

load '../../lib/bats/common'

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

WORKFLOWS="$PROJECT_ROOT/.github/workflows"
FORK_CLAUSE="github.event.pull_request.head.repo.fork != true"
REPO_CLAUSE="github.event.workflow_run.head_repository.full_name == github.repository"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# required_clause <trigger>
# Echoes the clause that the trigger requires of a job that runs on a
# self-hosted runner, nothing for a trigger that requires none, and returns 1
# for a trigger this check has no rule for.
required_clause() {
  case "$1" in
    pull_request) printf '%s\n' "$FORK_CLAUSE" ;;
    workflow_run) printf '%s\n' "$REPO_CLAUSE" ;;
    schedule | workflow_dispatch | push) ;;
    *) return 1 ;;
  esac
}

# need_mikefarah_yq
# Fails the test unless yq is the mikefarah one, whose expression language
# workflow_jobs uses. It fails instead of skipping: a skipped test passes the
# run, and this file is the only check of the fork guards.
need_mikefarah_yq() {
  command -v yq >/dev/null 2>&1 && yq --version 2>&1 | grep -q mikefarah ||
    fail "mikefarah yq is required: the self-hosted fork guard cannot run without it"
}

# workflow_jobs <dir>
# Echoes "<file> <job> <self-hosted> <uses> <if>" for every job of the
# workflows in <dir>. <self-hosted> is true when runs-on: is a runner group,
# or holds a string that names self-hosted or is neither an expression nor a
# GitHub-hosted image label, and false otherwise, a job without runs-on:
# included. <uses> is the job's uses: or -, and <if> its if:, the lines of a
# block scalar joined; it comes last, since it holds spaces. Returns 1,
# naming the file, when yq cannot read a workflow.
workflow_jobs() {
  local f rows rc=0
  for f in "$1"/*.yaml "$1"/*.yml; do
    [ -f "$f" ] || continue
    if ! rows="$(yq -r '.jobs // {} | to_entries | .[] |
      .key + " " +
      ([.value["runs-on"] // [] | .. | select(tag == "!!map" or (tag == "!!str" and
        (test("self-hosted") or ((test("^[$][{][{]") or test("^(ubuntu|windows|macos)-[a-z0-9.-]+$")) | not))))] |
        length > 0 | tostring) + " " +
      (.value.uses // "-") + " " +
      (.value.if // "" | tostring | sub("\n"; " "))' "$f")"; then
      printf 'yq cannot read %s\n' "$f" >&2
      rc=1
      continue
    fi
    [ -z "$rows" ] || printf '%s\n' "$rows" | sed "s|^|${f##*/} |"
  done
  return "$rc"
}

# self_hosted_jobs <dir>
# Echoes "<file> <job>" for every job of the workflows in <dir> that
# workflow_jobs counts as self-hosted.
self_hosted_jobs() {
  workflow_jobs "$1" | awk '$3 == "true" { print $1, $2 }'
}

# check_guard <file> <job> <if> <triggers> <what>
# Echoes one problem line per trigger in the list whose clause the job's own
# if: lacks, and one per trigger this check has no rule for. <what> says how
# the job reaches the runner.
check_guard() {
  local trigger clause
  for trigger in $4; do
    if ! clause="$(required_clause "$trigger")"; then
      printf '%s: job %s %s on %s, a trigger this check has no rule for\n' "$1" "$2" "$5" "$trigger"
      continue
    fi
    [ -n "$clause" ] || continue
    case "$3" in
      *"$clause"*) ;;
      *) printf '%s: job %s %s on %s, and its if: lacks %s\n' "$1" "$2" "$5" "$trigger" "$clause" ;;
    esac
  done
}

# check_self_hosted_fork_guards <dir>
# Echoes every problem it finds in the workflows of <dir>, sorted, and
# returns 1 when there is one.
check_self_hosted_fork_guards() {
  local dir="$1" jobs f job hosted cond triggers own found
  local caller_file caller_job caller_uses caller_cond caller_triggers
  jobs="$(workflow_jobs "$dir")" || return 1
  {
    if ! awk '$3 == "true" { found = 1 } END { exit !found }' <<<"$jobs"; then
      printf 'no self-hosted job found in %s\n' "$dir"
    fi
    while read -r f job hosted _ cond; do
      [ "$hosted" = true ] || continue
      triggers="$(workflow_triggers "$dir/$f")"
      if [ -z "$triggers" ]; then
        printf '%s: no trigger found under "on":\n' "$f"
        continue
      fi
      own="$(printf '%s\n' "$triggers" | grep -vx workflow_call || true)"
      check_guard "$f" "$job" "$cond" "$own" "runs on self-hosted"
      grep -qx workflow_call <<<"$triggers" || continue
      found=0
      while read -r caller_file caller_job _ caller_uses caller_cond; do
        [ "$caller_uses" = "./.github/workflows/$f" ] || continue
        found=1
        caller_triggers="$(workflow_triggers "$dir/$caller_file")"
        if grep -qx workflow_call <<<"$caller_triggers"; then
          printf '%s: job %s calls %s from a workflow_call workflow, which this check does not follow\n' \
            "$caller_file" "$caller_job" "$f"
          continue
        fi
        check_guard "$caller_file" "$caller_job" "$caller_cond" "$caller_triggers" "calls $f"
      done <<<"$jobs"
      if [ "$found" -eq 0 ]; then
        printf '%s: self-hosted workflow_call workflow that no job calls\n' "$f"
      fi
    done <<<"$jobs"
  } | sort | grep . && return 1
  return 0
}

# copy_workflows <file>...
# Copies the named workflows into a fresh directory under BATS_TEST_TMPDIR
# and echoes its path. Only YAML is copied, never a script.
copy_workflows() {
  local dir="$BATS_TEST_TMPDIR/workflows" f
  mkdir -p "$dir"
  for f in "$@"; do
    cp "$WORKFLOWS/$f" "$dir/$f"
  done
  printf '%s\n' "$dir"
}

# drop_line_in_job <file> <job> <line>
# Removes the exact line from the body of the job, in place.
drop_line_in_job() {
  awk -v key="  $2:" -v drop="$3" '
    $0 == key { in_job = 1; print; next }
    in_job && /^  [#a-z0-9-]/ { in_job = 0 }
    in_job && $0 == drop { next }
    { print }
  ' "$1" >"$1.new"
  mv "$1.new" "$1"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "every self-hosted job of the tree keeps a fork off in its own if:" {
  need_mikefarah_yq
  local hosted
  hosted="$(self_hosted_jobs "$WORKFLOWS")"
  local job
  for job in "ci.yaml test-integration" "e2e-operator-upgrade.yaml upgrade" \
    "flux-path.yaml controlplane" "performance.yaml baseline" \
    "ci-tempest.yaml tempest" "ci-e2e-infra.yaml e2e-infra"; do
    soft assert_contains "the check finds $job" "$hosted" "$job"
  done
  assert_gte "the check finds at least 21 self-hosted jobs" \
    "$(printf '%s\n' "$hosted" | grep -c .)" 21

  run check_self_hosted_fork_guards "$WORKFLOWS"
  assert_eq "the check reports no problem on the tree" "" "$output"
  assert_eq "the check exits 0 on the tree" 0 "$status"
}

@test "a calling job without the fork clause fails, naming the job and its file" {
  need_mikefarah_yq
  local dir
  dir="$(copy_workflows ci.yaml ci-e2e-prometheus.yaml)"
  drop_line_in_job "$dir/ci.yaml" e2e-prometheus "      $FORK_CLAUSE &&"
  if cmp -s "$WORKFLOWS/ci.yaml" "$dir/ci.yaml"; then
    fail "the fixture still holds the fork clause of e2e-prometheus"
  fi

  run check_self_hosted_fork_guards "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_contains "the check names the job, the file and the clause" "$output" \
    "ci.yaml: job e2e-prometheus calls ci-e2e-prometheus.yaml on pull_request"
  assert_contains "the check names the missing clause" "$output" "lacks $FORK_CLAUSE"
}

@test "a self-hosted job of a pull_request workflow without the clause fails" {
  need_mikefarah_yq
  local dir
  dir="$(copy_workflows ci.yaml)"
  sed "s/github.event_name == 'pull_request' \&\& $FORK_CLAUSE \&\& needs.changes.outputs.go == 'true'/github.event_name == 'pull_request' \&\& needs.changes.outputs.go == 'true'/" \
    "$WORKFLOWS/ci.yaml" >"$dir/ci.yaml"
  if cmp -s "$WORKFLOWS/ci.yaml" "$dir/ci.yaml"; then
    fail "the fixture still holds the fork clause of test-integration"
  fi

  run check_self_hosted_fork_guards "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_contains "the check names test-integration in ci.yaml" "$output" \
    "ci.yaml: job test-integration runs on self-hosted on pull_request, and its if: lacks $FORK_CLAUSE"
  # The copy holds no reusable workflow, so test-integration is the only
  # self-hosted job it has.
  assert_not_contains "no other job of ci.yaml is reported" "$output" "job e2e-"
}

@test "upgrade without the repository clause fails, naming upgrade" {
  need_mikefarah_yq
  local dir
  dir="$(copy_workflows operator-upgrade.yaml e2e-operator-upgrade.yaml)"
  drop_line_in_job "$dir/operator-upgrade.yaml" upgrade "      $REPO_CLAUSE &&"
  if cmp -s "$WORKFLOWS/operator-upgrade.yaml" "$dir/operator-upgrade.yaml"; then
    fail "the fixture still holds the repository clause of upgrade"
  fi

  run check_self_hosted_fork_guards "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check names upgrade and the missing clause" \
    "operator-upgrade.yaml: job upgrade calls e2e-operator-upgrade.yaml on workflow_run, and its if: lacks $REPO_CLAUSE" \
    "$output"
}

@test "a directory without a self-hosted job fails instead of passing on nothing" {
  need_mikefarah_yq
  local empty="$BATS_TEST_TMPDIR/empty"
  mkdir -p "$empty"
  run check_self_hosted_fork_guards "$empty"
  assert_eq "an empty directory fails" 1 "$status"
  assert_eq "the check says so" "no self-hosted job found in $empty" "$output"

  local dir
  dir="$(copy_workflows deploy-docs.yaml cleanup-images.yaml)"
  run check_self_hosted_fork_guards "$dir"
  assert_eq "a directory of GitHub-hosted workflows fails" 1 "$status"
  assert_eq "the check says so" "no self-hosted job found in $dir" "$output"
}

@test "a self-hosted workflow_call workflow that no job calls fails, naming it" {
  need_mikefarah_yq
  local dir
  dir="$(copy_workflows ci-e2e-infra.yaml)"
  run check_self_hosted_fork_guards "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check names the workflow" \
    "ci-e2e-infra.yaml: self-hosted workflow_call workflow that no job calls" "$output"
}

@test "a schedule and dispatch workflow needs no clause until it gains pull_request" {
  need_mikefarah_yq
  local dir
  dir="$(copy_workflows performance.yaml)"
  run check_self_hosted_fork_guards "$dir"
  assert_eq "performance.yaml passes as it is" 0 "$status"

  awk '{ print } /^"on":$/ { print "  pull_request:" }' "$WORKFLOWS/performance.yaml" >"$dir/performance.yaml"
  if cmp -s "$WORKFLOWS/performance.yaml" "$dir/performance.yaml"; then
    fail "the fixture did not gain a pull_request trigger"
  fi
  run check_self_hosted_fork_guards "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_contains "the check names baseline" "$output" \
    "performance.yaml: job baseline runs on self-hosted on pull_request"
}

@test "a trigger the check has no rule for fails, naming the job and the trigger" {
  need_mikefarah_yq
  local dir
  dir="$(copy_workflows performance.yaml)"
  awk '{ print } /^"on":$/ { print "  pull_request_target:" }' "$WORKFLOWS/performance.yaml" >"$dir/performance.yaml"
  if cmp -s "$WORKFLOWS/performance.yaml" "$dir/performance.yaml"; then
    fail "the fixture did not gain a pull_request_target trigger"
  fi
  run check_self_hosted_fork_guards "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check names baseline and the trigger" \
    "performance.yaml: job baseline runs on self-hosted on pull_request_target, a trigger this check has no rule for" \
    "$output"
}

@test "a job on self-hosted, a runner group or a custom label is found under any job name" {
  need_mikefarah_yq
  local dir="$BATS_TEST_TMPDIR/workflows"
  mkdir -p "$dir"
  cat >"$dir/forms.yaml" <<'EOF'
"on":
  pull_request:
jobs:
  e2e_list:
    runs-on:
      - self-hosted
      - linux
    steps: []
  E2E-group:
    runs-on:
      group: runners
      labels: [self-hosted]
    if: github.event.pull_request.head.repo.fork != true
    steps: []
  group_only:
    runs-on:
      group: runners
    steps: []
  custom:
    runs-on: [linux, gpu]
    steps: []
  hosted:
    runs-on: ubuntu-latest
    steps: []
  reusable:
    uses: ./.github/workflows/other.yaml
EOF
  assert_eq "the list, group and custom label forms are found, the hosted and calling jobs are not" \
    "forms.yaml e2e_list
forms.yaml E2E-group
forms.yaml group_only
forms.yaml custom" "$(self_hosted_jobs "$dir")"

  run check_self_hosted_fork_guards "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the jobs without the clause are named, nothing else" \
    "forms.yaml: job custom runs on self-hosted on pull_request, and its if: lacks $FORK_CLAUSE
forms.yaml: job e2e_list runs on self-hosted on pull_request, and its if: lacks $FORK_CLAUSE
forms.yaml: job group_only runs on self-hosted on pull_request, and its if: lacks $FORK_CLAUSE" \
    "$output"
}
