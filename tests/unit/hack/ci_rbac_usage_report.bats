#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-rbac-usage-report.sh, which takes the audit log from the node
# of a kind cluster and reports which RBAC grants an operator used:
#   - it keeps the events of the operator's ServiceAccount alone, hands them
#     to hack/audit-rbac-usage.py and reports the counts of its result
#   - a used triple that is not granted, and a log that has rotated as often
#     as it can, add a warning
#   - no OPERATOR, no audit event, a failed audit-rbac-usage.py and a python3
#     without PyYAML end the run
#
# Each test runs an unchanged copy of the script beside a stand-in
# audit-rbac-usage.py, which logs its arguments, writes the result in
# STAND_IN_RESULT to its --json file and exits with STAND_IN_STATUS. The
# docker fake answers for the node of a cluster that does not have the
# default name. tests/unit/hack/audit_rbac_usage.bats tests the real tool.
# The tests need python3 with PyYAML, which the script checks for.
#
# Usage: bin/bats tests/unit/hack/ci_rbac_usage_report.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

# The namespace of the ServiceAccount is the default of the script.
unset OPERATOR_NAMESPACE

SERVICE_ACCOUNT=system:serviceaccount:keystone-system:keystone-operator
# The two docker calls of the script, with each * as a plain character.
READ_LOG='exec audit-control-plane sh -c cat /var/log/kubernetes/kube-apiserver-audit\*.log 2>/dev/null'
COUNT_ROTATED='exec audit-control-plane sh -c ls /var/log/kubernetes/kube-apiserver-audit-\*.log 2>/dev/null | wc -l'

# event <verb> <username>
# One line of the audit log.
event() {
  printf '{"verb":"%s","user":{"username":"%s"}}\n' "$@"
}

# result <triples>
# The JSON the tool writes: four used triples, three unused verbs in two
# rows, and the triples as the ones that are used but not granted.
result() {
  printf '{"keystone":{"used":[1,2,3,4],"unused":[{"verbs":["get","list"]},{"verbs":["watch"]}],"used_not_granted":[%s]}}\n' "$1"
}

setup() {
  python3 -c 'import yaml' 2>/dev/null || skip "python3 with PyYAML is not installed"
  mkdir "$BATS_TEST_TMPDIR/hack"
  cp -p "$PROJECT_ROOT/hack/ci-rbac-usage-report.sh" "$BATS_TEST_TMPDIR/hack/"
  cat >"$BATS_TEST_TMPDIR/hack/audit-rbac-usage.py" <<'PY'
import os
import sys

with open(__file__ + ".args", "w", encoding="utf-8") as log:
    log.write(" ".join(sys.argv[1:]))
with open(sys.argv[sys.argv.index("--json") + 1], "w", encoding="utf-8") as handle:
    handle.write(os.environ["STAND_IN_RESULT"])
sys.exit(int(os.environ["STAND_IN_STATUS"]))
PY
  export OPERATOR=keystone
  export KIND_CLUSTER=audit
  export OUT_DIR="$BATS_TEST_TMPDIR/report"
  export STAND_IN_STATUS=0
  STAND_IN_RESULT="$(result '')"
  export STAND_IN_RESULT
  OPERATOR_EVENTS="$(event list "$SERVICE_ACCOUNT" && event watch "$SERVICE_ACCOUNT")"
  stub_on docker "$READ_LOG" --out "$(event get system:admin)
$OPERATOR_EVENTS
$(event get "$SERVICE_ACCOUNT-tests")
$(event get system:serviceaccount:nova-system:nova-operator)"
  stub_on docker "$COUNT_ROTATED" --out 0
  NOTICE="::notice::RBAC usage of keystone-operator: 4 triples used, 3 granted verbs unused in 2 rows, 0 used but not granted ($OUT_DIR/keystone.json)"
}

# run_report
# Runs the copy of the script.
run_report() {
  run --separate-stderr with_stubs bash "$BATS_TEST_TMPDIR/hack/ci-rbac-usage-report.sh"
}

@test "it reports the usage of the operator and keeps the events of its ServiceAccount" {
  run_report
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it reports the counts" "$NOTICE" "$output"
  assert_eq "audit.jsonl holds the events of the ServiceAccount alone" \
    "$OPERATOR_EVENTS" "$(cat "$OUT_DIR/audit.jsonl")"
  assert_eq "it hands the events and the ServiceAccount to the tool" \
    "--audit-log $OUT_DIR/audit.jsonl --operator keystone --namespace keystone-system --json $OUT_DIR/keystone.json" \
    "$(cat "$BATS_TEST_TMPDIR/hack/audit-rbac-usage.py.args")"
}

@test "a used triple that is not granted adds a warning" {
  STAND_IN_RESULT="$(result 5)"
  run_report
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it counts the triple and warns about it" \
    "${NOTICE/ 0 used but/ 1 used but}
::warning::keystone-operator used 1 triples its ClusterRole does not grant; see USED, NOT GRANTED above" \
    "$output"
}

@test "a run without OPERATOR exits 1" {
  unset OPERATOR
  run_report
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it says what is missing on stderr" \
    "::error::OPERATOR must be set (e.g. OPERATOR=keystone)" "$stderr"
  assert_eq "it calls no docker" "" "$(stub_calls docker)"
}

@test "a node without an audit event exits 1" {
  stub_on docker "$READ_LOG" --rc 1
  run_report
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it names the kind config on stderr" \
    "::error::no audit event: was the cluster created with hack/kind-config-audit.yaml?" "$stderr"
  assert_eq "it reports nothing" "" "$output"
}

@test "ten rotations of the log add a warning" {
  stub_on docker "$COUNT_ROTATED" --out 10
  run_report
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it warns before the report" \
    "::warning::the audit log of audit-control-plane rotated 10 times, the most it keeps; the oldest events may be gone and show up as UNUSED
$NOTICE" "$output"
}

@test "nine rotations of the log add no warning" {
  stub_on docker "$COUNT_ROTATED" --out 9
  run_report
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it prints the report alone" "$NOTICE" "$output"
}

@test "the status of the tool is passed on" {
  # python3 itself exits 1 or 2 when it cannot run a file.
  STAND_IN_STATUS=7
  run_report
  assert_eq "the script exits with the status of the tool" 7 "$status"
  assert_eq "it names the status and the ServiceAccount on stderr" \
    "::error::hack/audit-rbac-usage.py exited 7 for $SERVICE_ACCOUNT" "$stderr"
  assert_eq "it reports nothing" "" "$output"
}

@test "a python3 without PyYAML exits 1" {
  stub_on python3 '-c import yaml' --rc 1 --err 'the stub has no module yaml'
  run_report
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it says what is missing on stderr" \
    "::error::hack/audit-rbac-usage.py needs python3 with PyYAML" "$stderr"
  assert_eq "it tries the import and calls no docker" "python3 -c import yaml" "$(stub_calls)"
}
