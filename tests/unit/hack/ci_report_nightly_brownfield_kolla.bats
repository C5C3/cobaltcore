#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-report-nightly-brownfield-kolla.sh with a stubbed gh, a
# stubbed hack/ci-report-red-run.sh that logs its env, and the real jq:
#   - a job with conclusion success and green steps files nothing, exits 0 and
#     prints "the leg is green"; gh lists the latest jobs of every page;
#   - a job with conclusion failure or cancelled, and one still in_progress,
#     each file one issue "Nightly brownfield Kolla leg is red" with that
#     result, the run URL, the commit and SUMMARY_FILE;
#   - a job with conclusion success and a step with conclusion failure or
#     cancelled files one issue with the result failure;
#   - a listing without the job and a skipped job file nothing, exit 0 and
#     print "the leg did not run" with the reason;
#   - the job on the second page of the listing is read;
#   - a failing gh call, a listing that is no JSON, a gh that prints [], a page
#     without a jobs array and an empty listing exit 1, say nothing was filed
#     and file nothing;
#   - an empty RUN_ID or RUN_URL exits 1 before any gh call;
#   - a failed filing exits 1 and names the title.
#
# Usage: bin/bats tests/unit/hack/ci_report_nightly_brownfield_kolla.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

unset RUN_ID RUN_URL REPORT_SHA SUMMARY_FILE

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
  HACK="$TMP_DIR/hack"
  GH_LOG="$TMP_DIR/gh.log"
  CALLS="$TMP_DIR/calls.log"
  make_stubs
  reset
}

RUN="https://github.com/C5C3/cobaltcore/actions/runs/123"
SHA="0123456789abcdef0123456789abcdef01234567"
JOB="e2e-brownfield-kolla / e2e-brownfield-kolla"
TITLE="Nightly brownfield Kolla leg is red"
RECORD="_output/nightly-brownfield-kolla/record.md"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# make_stubs
# The reporter is copied beside a ci-report-red-run.sh stub, which appends
# "TITLE|RESULT|RUN_URL|SHA|SUMMARY_FILE" to $CALLS and fails when
# $STUB_FAIL_FILING is set. gh logs its arguments to $GH_LOG and prints
# $STUB_JOBS; it fails when $STUB_LIST_FAIL is set.
make_stubs() {
  mkdir -p "$HACK"
  cp "$PROJECT_ROOT/hack/ci-report-nightly-brownfield-kolla.sh" "$HACK/"
  cat >"$HACK/ci-report-red-run.sh" <<'STUB'
#!/bin/bash
echo "${REPORT_TITLE}|${REPORT_RESULT}|${RUN_URL}|${REPORT_SHA:-}|${SUMMARY_FILE:-}" >>"$CALLS"
[ -z "${STUB_FAIL_FILING:-}" ]
STUB
  stub_script gh <<'STUB'
line=""
for a in "$@"; do line="$line[$a]"; done
echo "$line" >>"$GH_LOG"
if [ -n "${STUB_LIST_FAIL:-}" ]; then
  echo "HTTP 502: Bad Gateway" >&2
  exit 1
fi
printf '%s\n' "$STUB_JOBS"
STUB
  chmod +x "$HACK"/*
}

# job <name> <status> <conclusion> [<step-conclusion>...] — one job of the
# listing with one step per step conclusion; a conclusion "-" is null.
job() {
  local name="$1" status="$2" conclusion="$3"
  shift 3
  jq -nc --arg n "$name" --arg s "$status" --arg c "$conclusion" '
    {name: $n, status: $s, conclusion: (if $c == "-" then null else $c end),
     html_url: "https://github.com/C5C3/cobaltcore/actions/runs/123/job/1",
     steps: ($ARGS.positional | to_entries
             | map({number: (.key + 1), name: "step \(.key + 1)",
                    status: "completed", conclusion: .value}))}' --args "$@"
}

# kolla <status> <conclusion> [<step-conclusion>...] — the brownfield Kolla
# job, named as GitHub names a job of the workflow the e2e-brownfield-kolla job
# calls.
kolla() {
  job "$JOB" "$@"
}

# others — jobs of the night beside it.
others() {
  job changes completed success success
  job "build-e2e-images / build-e2e-images" completed success success
  job "e2e-chaos-random / e2e-chaos-random" completed failure success failure
}

# page <job-json...> — one page of the listing.
page() {
  printf '%s\n' "$@" | jq -sc '{total_count: length, jobs: .}'
}

# reset — empty the logs and the stub knobs.
reset() {
  : >"$GH_LOG"
  : >"$CALLS"
  unset STUB_LIST_FAIL STUB_FAIL_FILING
  STUB_JOBS=""
}

# run_report [ENV=value ...] — run the reporter on the stubs; OUT holds stdout,
# ERR stderr, RC the exit code.
run_report() {
  RC=0
  OUT="$(with_stubs env GH_LOG="$GH_LOG" CALLS="$CALLS" \
    STUB_JOBS="$STUB_JOBS" STUB_LIST_FAIL="${STUB_LIST_FAIL:-}" \
    STUB_FAIL_FILING="${STUB_FAIL_FILING:-}" \
    RUN_ID=123 RUN_URL="$RUN" REPORT_SHA="$SHA" SUMMARY_FILE="$RECORD" "$@" \
    bash "$HACK/ci-report-nightly-brownfield-kolla.sh" 2>"$TMP_DIR/stderr")" || RC=$?
  ERR="$(cat "$TMP_DIR/stderr")"
}

# calls — the filed titles and results, one "TITLE|RESULT" per line.
calls() {
  cut -d'|' -f1,2 "$CALLS"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a green job files nothing" {
  STUB_JOBS="$(page "$(others)" "$(kolla completed success success success success)")"

  run_report
  assert_eq "it exits 0" "0" "$RC"
  assert_eq "it says the job is green" "the leg is green" "$OUT"
  assert_eq "nothing is filed" "" "$(calls)"
  assert_eq "gh lists the latest jobs of every page" \
    "[api][--paginate][repos/{owner}/{repo}/actions/runs/123/jobs?filter=latest&per_page=100]" \
    "$(cat "$GH_LOG")"
}

@test "a red job files one issue with its result" {
  local case conclusion status want
  for case in "completed failure failure" "completed cancelled cancelled" "in_progress - in_progress" \
    "completed timed_out timed_out"; do
    read -r status conclusion want <<<"$case"
    echo "Test: status $status, conclusion $conclusion files the result $want"
    reset
    STUB_JOBS="$(page "$(others)" "$(kolla "$status" "$conclusion" success failure)")"

    run_report
    assert_eq "it exits 0" "0" "$RC"
    assert_eq "one issue with the result $want" "$TITLE|$want" "$(calls)"
    assert_eq "with the run URL, the commit and the record" "$RUN|$SHA|$RECORD" \
      "$(cut -d'|' -f3- "$CALLS")"
    assert_contains "it says what it files" "$OUT" "the leg is red ($want)"
  done
}

@test "a green job with a red step files the result failure" {
  local step
  for step in failure cancelled; do
    echo "Test: a step with conclusion $step"
    reset
    STUB_JOBS="$(page "$(others)" "$(kolla completed success success "$step" success)")"

    run_report
    assert_eq "it exits 0" "0" "$RC"
    assert_eq "one issue with the result failure" "$TITLE|failure" "$(calls)"
  done

  echo "Test: skipped steps are no red step"
  reset
  STUB_JOBS="$(page "$(kolla completed success success skipped success)")"
  run_report
  assert_eq "nothing is filed" "" "$(calls)"
  assert_eq "it says the job is green" "the leg is green" "$OUT"
}

@test "a job that did not run files nothing" {
  echo "Test: a listing without the job"
  STUB_JOBS="$(page "$(others)")"
  run_report
  assert_eq "it exits 0" "0" "$RC"
  assert_eq "it says the job is missing" "the leg did not run (missing)" "$OUT"
  assert_eq "nothing is filed" "" "$(calls)"

  echo "Test: a skipped job"
  reset
  STUB_JOBS="$(page "$(others)" "$(kolla completed skipped)")"
  run_report
  assert_eq "it exits 0" "0" "$RC"
  assert_eq "it says the job was skipped" "the leg did not run (skipped)" "$OUT"
  assert_eq "nothing is filed" "" "$(calls)"

  echo "Test: a listing without any job"
  reset
  STUB_JOBS='{"total_count": 0, "jobs": []}'
  run_report
  assert_eq "it exits 0" "0" "$RC"
  assert_eq "it says the job is missing" "the leg did not run (missing)" "$OUT"
  assert_eq "nothing is filed" "" "$(calls)"
}

@test "the job on the second page is read" {
  STUB_JOBS="$(page "$(others)")"$'\n'"$(page "$(kolla completed failure failure)")"

  run_report
  assert_eq "the job on the second page is filed" "$TITLE|failure" "$(calls)"
}

@test "a broken listing files nothing" {
  local name
  for name in "a failing gh call" "a listing that is no JSON" "a gh that prints []" \
    "a page without a jobs array" "an empty listing"; do
    echo "Test: $name exits 1 and files nothing"
    reset
    case "$name" in
      "a failing gh call") STUB_LIST_FAIL=1 ;;
      "a listing that is no JSON") STUB_JOBS='<html>502 Bad Gateway</html>' ;;
      "a gh that prints []") STUB_JOBS='[]' ;;
      "a page without a jobs array")
        STUB_JOBS="$(page "$(kolla completed failure failure)")"$'\n''{"message": "Not Found"}'
        ;;
      "an empty listing") STUB_JOBS="" ;;
    esac

    run_report
    assert_eq "it exits 1" "1" "$RC"
    assert_contains "it says nothing was filed" "$ERR" \
      "ERROR: listing the jobs of run 123 failed; nothing was filed"
    assert_eq "nothing is filed" "" "$(calls)"
  done
}

@test "an empty input stops before gh" {
  local var
  for var in RUN_ID RUN_URL; do
    echo "Test: an empty $var exits 1 before any gh call"
    reset
    STUB_JOBS="$(page "$(kolla completed failure failure)")"

    run_report "$var="
    assert_eq "it exits 1" "1" "$RC"
    assert_eq "it names the variable" "ERROR: $var is empty" "$ERR"
    assert_eq "gh is never called" "" "$(cat "$GH_LOG")"
    assert_eq "nothing is filed" "" "$(calls)"
  done
}

@test "a failed filing exits 1 and names the title" {
  STUB_JOBS="$(page "$(kolla completed failure failure)")"
  STUB_FAIL_FILING=1

  run_report
  assert_eq "it exits 1" "1" "$RC"
  assert_eq "the filing was tried" "$TITLE|failure" "$(calls)"
  assert_eq "it names the title it could not file" "ERROR: not filed: $TITLE" "$ERR"
}
