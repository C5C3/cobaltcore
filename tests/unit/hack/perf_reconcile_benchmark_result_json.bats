#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the RESULT_JSON output of hack/perf-reconcile-benchmark.sh against a
# stub kubectl and a stub curl that serves two fixture scrapes:
#   - without RESULT_JSON the report on stdout is the golden block below,
#     byte for byte, so the nightly's opt-in changes nothing for a local run;
#   - with RESULT_JSON the report is the same, and the file holds the six
#     reconcile.1.* quantiles, the sub-reconciler ones null (no sample in the
#     window, printed nan), and the meta block perf-baseline.py reads;
#   - under a comma-decimal locale (de_DE) the report and the file still
#     carry decimal points;
#   - a red GATE_P95_SECONDS still leaves the file behind;
#   - the applied CR puts replicas under spec.deployment, the only place the
#     Keystone CRD has it;
#   - the CR is deleted after the scrapes, and the keystone-perf-token CR of
#     hack/perf-token-baseline.sh, which shares the name prefix, is neither
#     waited for nor deleted;
#   - the nightly's CR_COUNTS="1 3" writes the six quantiles of both counts
#     into one file, and the second count waits for and deletes all three CRs;
#   - no CR name and no database comes back in a later count, because the
#     MariaDB User and Grant of a deleted CR outlive it and a re-created CR of
#     the same name runs into their teardown.
#
# The fixture's end-to-end histogram has 5 reconciles in (0.005, 0.01] and 5
# in (0.01, 0.025]; the sub-reconciler histogram has the same counts in both
# scrapes.
#
# Usage: bin/bats tests/unit/hack/perf_reconcile_benchmark_result_json.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'
load '../../lib/bats/json'

BENCH="$PROJECT_ROOT/hack/perf-reconcile-benchmark.sh"

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
}

# The stub kubectl keeps its state in $STUB_DIR/state: applied.yaml (the last
# manifest applied), applied-all.yaml (every manifest applied) and applied
# (set while its CRs exist).
# shellcheck disable=SC2016 # the bodies expand in the stub
kubectl_rules() {
  stub_on kubectl '*' --exec 'echo "stub kubectl: unexpected call: $*" >&2; exit 1'
  stub_on kubectl '* delete *' --exec 'rm -f "$STUB_DIR/state/applied"; exit 0'
  stub_on kubectl '* port-forward *' --exec 'exec sleep 300'
  stub_on kubectl '* wait *'
  stub_on kubectl '* get keystone -o name' --exec '
    # The CR of hack/perf-token-baseline.sh shares the keystone-perf- prefix.
    echo "keystone.keystone.openstack.c5c3.io/keystone-perf-token"
    if [ -f "$STUB_DIR/state/applied" ]; then
      sed -n '\''s|^  name: \(keystone-perf-[0-9]*-[0-9]*\)$|keystone.keystone.openstack.c5c3.io/\1|p'\'' "$STUB_DIR/state/applied.yaml"
    fi
    exit 0'
  stub_on kubectl 'apply -f *' --exec '
    prev=""
    for a in "$@"; do
      if [ "$prev" = "-f" ]; then
        cp "$a" "$STUB_DIR/state/applied.yaml"
        cat "$a" >>"$STUB_DIR/state/applied-all.yaml"
      fi
      prev="$a"
    done
    touch "$STUB_DIR/state/applied"
    exit 0'
  stub_on kubectl '* get deploy *'
  stub_on kubectl 'version *'
}

# The stub curl answers the readiness probe, then the before scrape, then the
# after scrape, and starts over for the next count; it counts its calls in
# $STUB_DIR/state/curl.calls and logs them as "curl", without the arguments.
curl_stub() {
  stub_script --no-log curl <<'SH'
n=$(( $(cat "$STUB_DIR/state/curl.calls" 2>/dev/null || echo 0) + 1 ))
echo "$n" >"$STUB_DIR/state/curl.calls"
echo "curl" >>"$STUB_DIR/calls.log"
case "$(( (n - 1) % 3 ))" in
  0) exit 0 ;;
  1) cat "$STUB_DIR/state/before.txt" ;;
  2) cat "$STUB_DIR/state/after.txt" ;;
esac
SH
}

# new_stub — empty the stub state, declare both stubs and write the two fixture
# scrapes.
new_stub() {
  rm -rf "$BATS_TEST_TMPDIR/stubs"
  kubectl_rules
  curl_stub
  cat >"$STUB_DIR/state/before.txt" <<'EOF'
# HELP controller_runtime_reconcile_time_seconds Length of time per reconciliation per controller
# TYPE controller_runtime_reconcile_time_seconds histogram
controller_runtime_reconcile_time_seconds_bucket{controller="keystone",le="0.005"} 0
controller_runtime_reconcile_time_seconds_bucket{controller="keystone",le="0.01"} 0
controller_runtime_reconcile_time_seconds_bucket{controller="keystone",le="0.025"} 0
controller_runtime_reconcile_time_seconds_bucket{controller="keystone",le="+Inf"} 0
keystone_operator_reconcile_duration_seconds_bucket{sub_reconciler="database",le="0.01"} 3
keystone_operator_reconcile_duration_seconds_bucket{sub_reconciler="database",le="+Inf"} 3
EOF
  cat >"$STUB_DIR/state/after.txt" <<'EOF'
# HELP controller_runtime_reconcile_time_seconds Length of time per reconciliation per controller
# TYPE controller_runtime_reconcile_time_seconds histogram
controller_runtime_reconcile_time_seconds_bucket{controller="keystone",le="0.005"} 0
controller_runtime_reconcile_time_seconds_bucket{controller="keystone",le="0.01"} 5
controller_runtime_reconcile_time_seconds_bucket{controller="keystone",le="0.025"} 10
controller_runtime_reconcile_time_seconds_bucket{controller="keystone",le="+Inf"} 10
keystone_operator_reconcile_duration_seconds_bucket{sub_reconciler="database",le="0.01"} 3
keystone_operator_reconcile_duration_seconds_bucket{sub_reconciler="database",le="+Inf"} 3
EOF
}

# bench [VAR=value...] — run the benchmark with the stubs first on PATH, for
# one CR unless CR_COUNTS is given; BENCH_OUT holds stdout, BENCH_ERR stderr,
# BENCH_RC the exit code. The caller's locale passes through.
bench() {
  new_stub
  BENCH_RC=0
  env PATH="$STUB_DIR/bin:$PATH" \
    CR_COUNTS="1" SETTLE_SECONDS=0 IMAGE_TAG=2026.1 GATE_P95_SECONDS= RESULT_JSON= \
    "$@" bash "$BENCH" >"$TMP_DIR/stdout" 2>"$TMP_DIR/stderr" || BENCH_RC=$?
  BENCH_OUT="$(cat "$TMP_DIR/stdout")"
  BENCH_ERR="$(cat "$TMP_DIR/stderr")"
}

# The report of the fixture, as the script printed it before RESULT_JSON
# existed: a blank line, the heading, the two quantile lines, a blank line.
GOLDEN="$(printf '\n=== Reconcile latency for 1 CR(s) (settle 0s) ===\n  end-to-end (controller_runtime_reconcile_time_seconds): p50=0.0100s p95=0.0235s p99=0.0247s\n  sub-reconciler (keystone_operator_reconcile_duration_seconds): p50=nans p95=nans p99=nans\n\n')"

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "without RESULT_JSON the report is the golden block" {
  bench
  assert_eq "the benchmark exits 0" "0" "$BENCH_RC"
  assert_eq "stdout is the golden report" "$GOLDEN" "$BENCH_OUT"
  assert_not_contains "nothing is said about a result file" "$BENCH_ERR" "wrote"
}

@test "RESULT_JSON holds the six reconcile.1.* quantiles and the meta block" {
  local out="$TMP_DIR/nested/dir/r.json"
  bench RESULT_JSON="$out"
  assert_eq "the benchmark exits 0" "0" "$BENCH_RC"
  assert_eq "stdout is byte-identical to the run without RESULT_JSON" "$GOLDEN" "$BENCH_OUT"
  assert_contains "the file is logged on stderr" "$BENCH_ERR" "wrote $out"
  if [ ! -f "$out" ]; then
    fail "$out was not written"
  fi
  assert_eq "the metrics are the six reconcile.1.* keys" \
    '["reconcile.1.e2e_p50_s", "reconcile.1.e2e_p95_s", "reconcile.1.e2e_p99_s", "reconcile.1.sub_p50_s", "reconcile.1.sub_p95_s", "reconcile.1.sub_p99_s"]' \
    "$(json_field "$out" 'sorted(d["metrics"])')"
  assert_eq "e2e_p50_s is the printed p50" "0.01" "$(json_field "$out" 'd["metrics"]["reconcile.1.e2e_p50_s"]')"
  assert_eq "e2e_p95_s is the printed p95" "0.0235" "$(json_field "$out" 'd["metrics"]["reconcile.1.e2e_p95_s"]')"
  assert_eq "e2e_p99_s is the printed p99" "0.0247" "$(json_field "$out" 'd["metrics"]["reconcile.1.e2e_p99_s"]')"
  assert_eq "a nan quantile is written as null" "[null, null, null]" \
    "$(json_field "$out" '[d["metrics"]["reconcile.1.sub_p%d_s" % q] for q in (50, 95, 99)]')"
  assert_eq "meta.release is IMAGE_TAG" '"2026.1"' "$(json_field "$out" 'd["meta"]["release"]')"
  assert_eq "meta.cr_counts is CR_COUNTS" '"1"' "$(json_field "$out" 'd["meta"]["cr_counts"]')"
  assert_eq "meta.settle_seconds is SETTLE_SECONDS as a number" "0" "$(json_field "$out" 'd["meta"]["settle_seconds"]')"
  assert_not_empty "meta.measured_at is set" "$(json_field "$out" 'd["meta"]["measured_at"] or ""' | tr -d '"')"
}

@test "a red GATE_P95_SECONDS exits 1 and still writes RESULT_JSON" {
  local out="$TMP_DIR/gate.json"
  bench RESULT_JSON="$out" GATE_P95_SECONDS=0.01
  assert_eq "the benchmark exits 1" "1" "$BENCH_RC"
  assert_contains "the gate names the p95" "$BENCH_ERR" "end-to-end p95 0.0235s exceeds gate 0.01s"
  if [ -f "$out" ]; then
    assert_eq "the file holds the p95 the gate judged" "0.0235" \
      "$(json_field "$out" 'd["metrics"]["reconcile.1.e2e_p95_s"]')"
  else
    fail "$out was not written on a red gate"
  fi
}

@test "under a de_DE locale the report and RESULT_JSON keep decimal points" {
  local loc
  loc="$(locale -a 2>/dev/null | grep -iE '^de_DE\.utf-?8$' | head -1)"
  if [ -z "$loc" ]; then
    skip "no de_DE UTF-8 locale is installed"
  fi
  local out="$TMP_DIR/de.json"
  bench RESULT_JSON="$out" LC_ALL="$loc"
  assert_eq "the benchmark exits 0" "0" "$BENCH_RC"
  assert_eq "stdout is the golden report" "$GOLDEN" "$BENCH_OUT"
  assert_eq "the file parses and holds the p95 as a number" "0.0235" \
    "$(json_field "$out" 'd["metrics"]["reconcile.1.e2e_p95_s"]' 2>&1)"
}

@test "the applied CR sets spec.deployment.replicas, not spec.replicas" {
  bench
  local manifest="$STUB_DIR/state/applied.yaml"
  if [ ! -f "$manifest" ]; then
    fail "no manifest was applied"
  fi
  assert_eq "spec.deployment.replicas is 1" "1" \
    "$(awk '/^  deployment:$/ { d = 1; next } d && /^    replicas:/ { print $2; exit } /^  [a-z]/ { d = 0 }' "$manifest")"
  assert_file_not_matches "no replicas directly under spec" "$manifest" '^  replicas:'
}

@test "the benchmark deletes its CR after the scrapes" {
  bench
  local calls
  calls="$(stub_calls | sed 's/^kubectl //')"
  assert_contains "the CR is deleted with --wait" "$calls" \
    "-n openstack delete keystone.keystone.openstack.c5c3.io/keystone-perf-1-1 --wait=true --timeout=600s"
  assert_not_contains "the token measurement's CR is neither waited for nor deleted" "$calls" \
    "keystone.keystone.openstack.c5c3.io/keystone-perf-token"
  local last_curl first_delete
  last_curl="$(grep -n '^curl$' <<<"$calls" | tail -1 | cut -d: -f1)"
  first_delete="$(grep -n ' delete ' <<<"$calls" | head -1 | cut -d: -f1)"
  if [[ "${last_curl:-0}" =~ ^[0-9]+$ && "${first_delete:-0}" =~ ^[0-9]+$ ]] &&
    [ "${first_delete:-0}" -gt "${last_curl:-0}" ] && [ "${last_curl:-0}" -gt 0 ]; then
    check_passed "the delete (call ${first_delete}) comes after the last scrape (call ${last_curl})"
  else
    fail "the delete (call ${first_delete:-none}) does not come after the last scrape (call ${last_curl:-none})"
  fi
}

@test "the nightly's CR_COUNTS=\"1 3\" writes the quantiles of both counts" {
  local out="$TMP_DIR/two.json"
  bench CR_COUNTS="1 3" RESULT_JSON="$out"
  assert_eq "the benchmark exits 0" "0" "$BENCH_RC"
  if [ ! -f "$out" ]; then
    fail "$out was not written"
  fi
  assert_eq "the metrics are the six keys of each count" "true" \
    "$(json_field "$out" 'sorted(d["metrics"]) == sorted("reconcile.%d.%s_p%d_s" % (c, h, q) for c in (1, 3) for h in ("e2e", "sub") for q in (50, 95, 99))')"
  assert_eq "the second count has its own p95" "0.0235" "$(json_field "$out" 'd["metrics"]["reconcile.3.e2e_p95_s"]')"
  assert_eq "meta.cr_counts is CR_COUNTS" '"1 3"' "$(json_field "$out" 'd["meta"]["cr_counts"]')"
  local calls
  calls="$(stub_calls | sed 's/^kubectl //')"
  assert_contains "the three CRs of the second count are waited for" "$calls" \
    "wait --for=condition=Ready --timeout=600s keystone.keystone.openstack.c5c3.io/keystone-perf-3-1 keystone.keystone.openstack.c5c3.io/keystone-perf-3-2 keystone.keystone.openstack.c5c3.io/keystone-perf-3-3"
  assert_contains "and deleted" "$calls" \
    "delete keystone.keystone.openstack.c5c3.io/keystone-perf-3-1 keystone.keystone.openstack.c5c3.io/keystone-perf-3-2 keystone.keystone.openstack.c5c3.io/keystone-perf-3-3 --wait=true"
}

@test "no CR name and no database comes back in a later count" {
  bench CR_COUNTS="1 3"
  local manifest="$STUB_DIR/state/applied-all.yaml"
  if [ ! -f "$manifest" ]; then
    fail "no manifest was applied"
  fi
  assert_eq "four CRs were applied over both counts" "4" \
    "$(grep -c '^  name: keystone-perf-' "$manifest")"
  assert_eq "no CR name is applied twice" "" \
    "$(grep '^  name: keystone-perf-' "$manifest" | sort | uniq -d)"
  assert_eq "no database is applied twice" "" \
    "$(grep '^    database: keystone_perf_' "$manifest" | sort | uniq -d)"
}
