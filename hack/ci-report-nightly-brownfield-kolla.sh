#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-report-nightly-brownfield-kolla.sh — File a red night of the
# brownfield Kolla job on its tracking issue.
#
# The report-nightly-brownfield-kolla job of .github/workflows/ci.yaml runs it
# after every scheduled night. It lists the jobs of the run and reads the job
# "e2e-brownfield-kolla / e2e-brownfield-kolla", which the e2e-brownfield-kolla
# job of ci.yaml runs through ci-e2e-brownfield-kolla.yaml (#1951):
#
#   missing or skipped   prints "the leg did not run (<missing|skipped>)" and
#                        files nothing. The job skips only when the image
#                        build did not succeed, and report-nightly-chaos files
#                        that night as "Nightly chaos run is red".
#   success, and no step ended with failure or cancelled
#                        prints "the leg is green" and files nothing.
#   anything else        files "Nightly brownfield Kolla leg is red" through
#                        hack/ci-report-red-run.sh. The result is the job's
#                        conclusion, its status while it has not completed,
#                        and failure when only a step is red.
#
# The job runs with continue-on-error: true, so needs.<job>.result reads
# success for a red run too, and the script reads the listing instead. GitHub
# documents what continue-on-error does to the run, not what the listing
# reports as the job's conclusion, so the script reads the job's steps as well.
# No step of the job carries continue-on-error, so a red step is a red job.
# A failed listing exits 1 before any filing.
#
# Required env vars:
#   RUN_ID        — the workflow run to report
#   RUN_URL       — the URL of that run
# Optional env vars:
#   REPORT_SHA    — the commit the run tested; ci-report-red-run.sh names it
#   SUMMARY_FILE  — a Markdown file for the issue body: the record.md of the
#                   artifact e2e-brownfield-kolla-record
# gh reads GH_TOKEN and GH_REPO itself; the token needs actions: read and
# issues: write.
#
# Usage:
#   RUN_ID=123 RUN_URL=https://github.com/<owner>/<repo>/actions/runs/123 \
#     SUMMARY_FILE=_output/nightly-brownfield-kolla/record.md \
#     hack/ci-report-nightly-brownfield-kolla.sh
#
# Exit codes:
#   0 — the red job was filed, or there was nothing to file
#   1 — a required env var is empty, the listing failed, or the filing failed

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
JOB_NAME="e2e-brownfield-kolla / e2e-brownfield-kolla"
TITLE="Nightly brownfield Kolla leg is red"

for name in RUN_ID RUN_URL; do
  if [ -z "${!name:-}" ]; then
    echo "ERROR: ${name} is empty" >&2
    exit 1
  fi
done

listing_failed() {
  echo "ERROR: listing the jobs of run ${RUN_ID} failed; nothing was filed" >&2
  exit 1
}

# gh prints one object per page. Every page must be an object with a jobs
# array; anything else is no listing.
listing="$(gh api --paginate "repos/{owner}/{repo}/actions/runs/${RUN_ID}/jobs?filter=latest&per_page=100")" ||
  listing_failed
# One line for the first job of that name: its conclusion, its status, and
# "red" when one of its steps ended with failure or cancelled. "-" stands for
# an empty field, since read collapses adjacent tabs. No line when the listing
# lacks the job.
state="$(printf '%s' "${listing}" | jq -rs --arg name "${JOB_NAME}" '
  if length > 0 and all(.[]; type == "object" and (.jobs | type) == "array")
  then [.[].jobs[] | select(.name == $name)] | first // empty
       | [ (.conclusion // "-"),
           (.status // "-"),
           (if any((.steps // [])[]; .conclusion == "failure" or .conclusion == "cancelled")
            then "red" else "-" end) ]
       | @tsv
  else error("no listing") end' 2>/dev/null)" || listing_failed

if [ -z "${state}" ]; then
  echo "the leg did not run (missing)"
  exit 0
fi
IFS=$'\t' read -r conclusion status steps <<<"${state}"

if [ "${conclusion}" = "skipped" ]; then
  echo "the leg did not run (skipped)"
  exit 0
fi
if [ "${conclusion}" = "success" ] && [ "${steps}" != "red" ]; then
  echo "the leg is green"
  exit 0
fi

if [ "${conclusion}" = "success" ]; then
  result=failure
elif [ "${conclusion}" != "-" ]; then
  result="${conclusion}"
elif [ "${status}" != "-" ]; then
  result="${status}"
else
  result=unknown
fi

echo "the leg is red (${result}); filing \"${TITLE}\""
if ! REPORT_TITLE="${TITLE}" REPORT_RESULT="${result}" RUN_URL="${RUN_URL}" \
  REPORT_SHA="${REPORT_SHA:-}" SUMMARY_FILE="${SUMMARY_FILE:-}" \
  "${SCRIPT_DIR}/ci-report-red-run.sh" </dev/null; then
  echo "ERROR: not filed: ${TITLE}" >&2
  exit 1
fi
