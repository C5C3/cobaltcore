#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-quick-start-controlplane.sh with a stubbed kubectl and a stub
# onboarding script (ONBOARD_SCRIPT) and the real yq and jq:
#   - up against the real docs/quick-start-controlplane.md applies the
#     OVNCentral, waits for it, applies the ControlPlane, waits for the
#     MariaDB, reads the Secret, onboards `openstack controlplane` and
#     waits for the ControlPlane, in that order, and leaves stage at done;
#   - the copies it writes are the OVNCentral controlplane-ovn and the
#     ControlPlane controlplane in openstack, without publicEndpoint on port
#     443 and with the page's six on 8443;
#   - an empty doc, a doc without a `# controlplane.yaml` block, a ControlPlane
#     of another name, kind or namespace, an OVNCentral of another kind or
#     namespace or without a name, a missing yq and a non-numeric timeout exit
#     1 before any kubectl call, and of two `# controlplane.yaml` blocks the
#     first is applied;
#   - a failing OVNCentral wait, ControlPlane apply, MariaDB Ready wait,
#     onboarding or ControlPlane wait exits 1 with its ERROR: line, leaves
#     stage at the failed stage and runs nothing after it;
#   - a MariaDB that never appears exits 1 with its ERROR: line, the wait for
#     its creation gets the whole MARIADB_TIMEOUT, and the Ready wait gets
#     what is left of it, at least 1s;
#   - a failed Secret read and a Secret without root_token exit 1 before the
#     onboarding;
#   - the token reaches the onboarding script in BAO_TOKEN only, appears in no
#     argument and no output, and is unset before the ControlPlane wait;
#   - summary writes the stage (deploy-infra without a stage file, the
#     default STATE_DIR _output/flux-path the workflow relies on), the
#     conditions as table rows with a backtick in a message turned into a
#     quote, a placeholder for a ControlPlane without conditions and for no
#     OVNCentral, "(unavailable:" for each failed read and for output jq
#     cannot read, creates the file's directory, reads no Secret and exits 0;
#   - a usage error exits 2, and the script never sets -x.
# The up cases are skipped when yq is not on PATH.
#
# Usage: bin/bats tests/unit/hack/ci_quick_start_controlplane.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

QS_SH="$PROJECT_ROOT/hack/ci-quick-start-controlplane.sh"
QUICK_START_DOC_REAL="$PROJECT_ROOT/docs/quick-start-controlplane.md"

# The script's knobs come from the environment; a developer's own must not
# leak into the cases.
unset QUICK_START_DOC ONBOARD_SCRIPT STATE_DIR CONTROLPLANE_NAME KIND_HOST_PORT \
  OVN_TIMEOUT MARIADB_TIMEOUT READY_TIMEOUT BAO_TOKEN

setup() {
  TMP_DIR="$BATS_TEST_TMPDIR"
  ONBOARD_STUB="$TMP_DIR/onboard.sh"
  ONBOARD_ENV_LOG="$TMP_DIR/onboard.env"
  WAIT_ENV_LOG="$TMP_DIR/wait.env"
  make_stubs
}

STUB_TOKEN="s.stub-root-token-7f3a9c"
CASE_NO=0

# The ControlPlane and OVNCentral the summary reads.
CP_JSON='{"status":{"conditions":[
  {"type":"KeystoneReady","status":"True","reason":"Ready","message":"Keystone is Ready"},
  {"type":"GlanceReady","status":"False","reason":"Failed","message":"run `kubectl describe` now"},
  {"type":"Ready","status":"False","reason":"NovaNotReady","message":"waiting for a|b\nnext"}]}}'
OVN_JSON='{"items":[{"metadata":{"name":"controlplane-ovn"},"status":{"conditions":[
  {"type":"Ready","status":"True","reason":"Ready","message":"all databases up"}]}}]}'

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

have() { command -v "$1" >/dev/null 2>&1; }

# make_stubs
# Drops every rule and log and declares the stubs again, with the default
# answers of kubectl. run_qs declares the answers that its NAME=VALUE pairs
# change. kubectl answers:
#   apply -f <f>          ok; fails when $STUB_FAIL_APPLY_CP and <f> holds
#                         the ControlPlane
#   wait ovncentral/*     ok; fails when $STUB_FAIL_WAIT_OVN
#   wait --for=create     ok after $STUB_CREATE_SLEEP seconds (default 0);
#                         times out when $STUB_MARIADB_NEVER
#   wait mariadb/*        ok; times out when $STUB_FAIL_WAIT_MARIADB
#   get secret            the base64 of $STUB_INIT_OUTPUT; fails when
#                         $STUB_SECRET_FAIL
#   wait controlplane/*   logs BAO_TOKEN=<value> to $WAIT_ENV_LOG; fails when
#                         $STUB_FAIL_WAIT_CP
#   get controlplane/*, get ovncentrals, get helmrelease, get gitrepository,…
#                         $CP_JSON, $OVN_JSON and a fixed table
# and fails every call when $STUB_ALL_FAIL.
# The onboarding stub logs `onboard <argv>` to calls.log and its BAO_TOKEN to
# $ONBOARD_ENV_LOG, then exits $STUB_ONBOARD_RC (default 0).
# shellcheck disable=SC2016 # the bodies expand in the stub
make_stubs() {
  rm -rf "$BATS_TEST_TMPDIR/stubs"
  stub_on kubectl '*' --exec '
    echo "error: stub: unexpected kubectl $*" >&2
    exit 1
'
  stub_on kubectl 'get gitrepository,helmrepository,kustomization *' \
    --out-raw $'NAME                    READY\ngitrepository/k-orc    True\n'
  stub_on kubectl 'get helmrelease *' \
    --out-raw $'NAMESPACE     NAME           READY\nc5c3-system   c5c3-operator  True\n'
  stub_on kubectl 'get ovncentrals *' --out "$OVN_JSON"
  stub_on kubectl 'get controlplane/*' --out "$CP_JSON"
  stub_on kubectl 'wait controlplane/*' --exec '
    echo "BAO_TOKEN=${BAO_TOKEN:-}" >>"$WAIT_ENV_LOG"
'
  secret_rule "{\"root_token\":\"$STUB_TOKEN\",\"unseal_keys_b64\":[\"k1\"]}"
  stub_on kubectl 'wait mariadb/*'
  stub_on kubectl 'wait --for=create *'
  stub_on kubectl 'wait ovncentral/*'
  stub_on kubectl 'apply -f *' --exec 'echo "applied $3"'

  cat >"$ONBOARD_STUB" <<'STUB'
#!/bin/bash
echo "onboard $*" >>"$STUB_DIR/calls.log"
printf '%s' "${BAO_TOKEN:-}" >"$ONBOARD_ENV_LOG"
exit "${STUB_ONBOARD_RC:-0}"
STUB
  chmod +x "$ONBOARD_STUB"
}

# secret_rule <init output> — `get secret` prints its base64.
secret_rule() {
  stub_on kubectl 'get secret *' --out-raw "$(printf '%s' "$1" | base64 | tr -d '\n')"
}

# run_qs [NAME=VALUE]... <args>...
# Run the script with the stubs on PATH, a fresh STATE_DIR and the leading
# NAME=VALUE pairs in its environment. A pair that changes an answer of kubectl
# becomes a rule of this run alone instead. $output holds stdout and stderr,
# $status the exit code. Sets STATE.
# shellcheck disable=SC2016 # the bodies expand in the stub
run_qs() {
  local all_fail=''
  CASE_NO=$((CASE_NO + 1))
  STATE="$TMP_DIR/state-$CASE_NO"
  make_stubs
  # A later NAME=VALUE overrides an earlier one in env's argument list.
  local assigns=(STATE_DIR="$STATE" ONBOARD_SCRIPT="$ONBOARD_STUB"
    ONBOARD_ENV_LOG="$ONBOARD_ENV_LOG" WAIT_ENV_LOG="$WAIT_ENV_LOG")
  while [ "$#" -gt 0 ]; do
    case "$1" in
      STUB_ALL_FAIL=?*) all_fail=1 ;;
      STUB_FAIL_APPLY_CP=?*)
        stub_on kubectl 'apply -f *' --exec '
    if grep -q "^kind: ControlPlane\$" "$3"; then
      echo "error: stub: admission webhook denied the request" >&2
      exit 1
    fi
    echo "applied $3"
'
        ;;
      STUB_FAIL_WAIT_OVN=?*)
        stub_on kubectl 'wait ovncentral/*' --exec '
    echo "error: timed out waiting for the condition on ovncentrals/${2#*/}" >&2
    exit 1
'
        ;;
      STUB_CREATE_SLEEP=?*) stub_on kubectl 'wait --for=create *' --exec "sleep ${1#*=}" ;;
      STUB_MARIADB_NEVER=?*)
        stub_on kubectl 'wait --for=create *' --rc 1 \
          --err "error: timed out waiting for the condition"
        ;;
      STUB_FAIL_WAIT_MARIADB=?*)
        stub_on kubectl 'wait mariadb/*' --rc 1 \
          --err "error: timed out waiting for the condition on mariadbs/openstack-db"
        ;;
      STUB_INIT_OUTPUT=*) secret_rule "${1#*=}" ;;
      STUB_SECRET_FAIL=?*)
        stub_on kubectl 'get secret *' --rc 1 \
          --err 'Error from server (Forbidden): secrets "openbao-init-keys" is forbidden'
        ;;
      STUB_FAIL_WAIT_CP=?*)
        stub_on kubectl 'wait controlplane/*' --exec '
    echo "BAO_TOKEN=${BAO_TOKEN:-}" >>"$WAIT_ENV_LOG"
    echo "error: timed out waiting for the condition on controlplanes/${2#*/}" >&2
    exit 1
'
        ;;
      CP_JSON=*) stub_on kubectl 'get controlplane/*' --out "${1#*=}" ;;
      OVN_JSON=*) stub_on kubectl 'get ovncentrals *' --out "${1#*=}" ;;
      [A-Z_]*=*) assigns+=("$1") ;;
      *) break ;;
    esac
    shift
  done
  # The failure of every call comes before every answer.
  if [ -n "$all_fail" ]; then
    stub_on kubectl '*' --rc 1 --err "error: stub: connection refused"
  fi
  rm -f "$ONBOARD_ENV_LOG" "$WAIT_ENV_LOG"
  run with_stubs env "${assigns[@]}" bash "$QS_SH" "$@"
}

# call_heads — The first three words of every logged call, one per line.
call_heads() {
  awk '{ print $1, $2, $3 }' "$STUB_DIR/calls.log"
}

# stage — The content of the stage file of the last run, or <absent>.
stage() {
  cat "$STATE/stage" 2>/dev/null || echo "<absent>"
}

# skip_without_yq — Skip the case without yq.
skip_without_yq() {
  if have yq; then
    return 0
  fi
  skip "yq not installed"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "up against the real page runs Steps 3 to 6 in order" {
  skip_without_yq

  run_qs up
  assert_eq "up exits 0" "0" "$status"
  assert_eq "the calls follow the page's steps" \
    "kubectl apply -f
kubectl wait ovncentral/controlplane-ovn
kubectl apply -f
kubectl wait --for=create
kubectl wait mariadb/openstack-db
kubectl get secret
onboard openstack controlplane
kubectl wait controlplane/controlplane" "$(call_heads)"
  assert_eq "the applies name the two copies" \
    "kubectl apply -f $STATE/controlplane-ovn.yaml
kubectl apply -f $STATE/controlplane.yaml" "$(stub_calls_matching '^kubectl apply ')"
  assert_eq "stage reads done" "done" "$(stage)"
  assert_contains "it ends on the Ready line" "$output" "OK: controlplane/controlplane in openstack is Ready"
}

@test "the copies are the page's OVNCentral and ControlPlane" {
  skip_without_yq

  run_qs up
  assert_eq "the OVN copy is the OVNCentral controlplane-ovn in openstack" \
    "OVNCentral controlplane-ovn openstack" \
    "$(yq '[.kind, .metadata.name, .metadata.namespace] | join(" ")' "$STATE/controlplane-ovn.yaml")"
  assert_eq "the CR copy is the ControlPlane controlplane in openstack" \
    "ControlPlane controlplane openstack" \
    "$(yq '[.kind, .metadata.name, .metadata.namespace] | join(" ")' "$STATE/controlplane.yaml")"
  assert_eq "on port 443 no service keeps a publicEndpoint" "0" \
    "$(yq '[.spec.services[] | select(has("publicEndpoint"))] | length' "$STATE/controlplane.yaml")"

  run_qs KIND_HOST_PORT=8443 up
  assert_eq "on 8443 up exits 0" "0" "$status"
  assert_eq "on 8443 the copy keeps the page's six publicEndpoint values" \
    "keystone=https://keystone.127-0-0-1.nip.io:8443/v3
glance=https://glance.127-0-0-1.nip.io:8443
placement=https://placement.127-0-0-1.nip.io:8443
barbican=https://barbican.127-0-0-1.nip.io:8443
neutron=https://neutron.127-0-0-1.nip.io:8443
nova=https://nova.127-0-0-1.nip.io:8443" \
    "$(yq '.spec.services | to_entries | .[] | select(.value | has("publicEndpoint")) | .key + "=" + .value.publicEndpoint' \
      "$STATE/controlplane.yaml")"
}

@test "a doc without one of the two blocks fails before any kubectl call" {
  skip_without_yq

  : >"$TMP_DIR/empty.md"
  run_qs QUICK_START_DOC="$TMP_DIR/empty.md" up
  assert_eq "an empty doc exits 1" "1" "$status"
  assert_contains "naming the OVN marker" "$output" \
    "$TMP_DIR/empty.md has no yaml block that starts with '# controlplane-ovn.yaml'"
  assert_eq "and calls no kubectl" "" "$(stub_calls)"

  printf '```yaml\n# controlplane-ovn.yaml\nkind: OVNCentral\n```\n' >"$TMP_DIR/ovn-only.md"
  run_qs QUICK_START_DOC="$TMP_DIR/ovn-only.md" up
  assert_eq "a doc without the ControlPlane block exits 1" "1" "$status"
  assert_contains "naming the ControlPlane marker" "$output" \
    "has no yaml block that starts with '# controlplane.yaml'"
  assert_eq "and calls no kubectl" "" "$(stub_calls)"
}

@test "a ControlPlane of another name fails before the apply" {
  skip_without_yq

  sed '/^# controlplane.yaml$/,/^```$/ s/^  name: controlplane$/  name: other/' \
    "$QUICK_START_DOC_REAL" >"$TMP_DIR/other.md"
  run_qs QUICK_START_DOC="$TMP_DIR/other.md" up
  assert_eq "up exits 1" "1" "$status"
  assert_contains "naming the field and both values" "$output" \
    "metadata.name is 'other', expected 'controlplane'"
  assert_eq "nothing is applied" "" "$(stub_calls_matching '^kubectl apply')"
}

# expect_extract_failure <label> <sed program> <message> — Run up against the
# page edited by the sed program; it must exit 1 with <message> before any
# kubectl call.
expect_extract_failure() {
  sed "$2" "$QUICK_START_DOC_REAL" >"$TMP_DIR/edit.md"
  run_qs QUICK_START_DOC="$TMP_DIR/edit.md" up
  assert_eq "$1 exits 1" "1" "$status"
  assert_contains "naming the field and both values" "$output" "$3"
  assert_eq "and calls no kubectl" "" "$(stub_calls)"
}

@test "a block of another kind or namespace, or without a name, fails before any kubectl call" {
  skip_without_yq

  expect_extract_failure "an OVNCentral of another kind" \
    '/^# controlplane-ovn.yaml$/,/^```$/ s/^kind: OVNCentral$/kind: Other/' \
    "controlplane-ovn.yaml: kind is 'Other', expected 'OVNCentral'"
  expect_extract_failure "an OVNCentral in another namespace" \
    '/^# controlplane-ovn.yaml$/,/^```$/ s/^  namespace: openstack$/  namespace: other/' \
    "controlplane-ovn.yaml: metadata.namespace is 'other', expected 'openstack'"
  expect_extract_failure "an OVNCentral without a name" \
    '/^# controlplane-ovn.yaml$/,/^```$/ { /^  name: controlplane-ovn$/d; }' \
    "controlplane-ovn.yaml: metadata.name is 'null', expected a name"
  expect_extract_failure "a ControlPlane of another kind" \
    '/^# controlplane.yaml$/,/^```$/ s/^kind: ControlPlane$/kind: Other/' \
    "controlplane.yaml: kind is 'Other', expected 'ControlPlane'"
  expect_extract_failure "a ControlPlane in another namespace" \
    '/^# controlplane.yaml$/,/^```$/ s/^  namespace: openstack$/  namespace: other/' \
    "controlplane.yaml: metadata.namespace is 'other', expected 'openstack'"
}

@test "of two # controlplane.yaml blocks the first is applied" {
  skip_without_yq

  awk '/^# controlplane.yaml$/ { n++ } n == 2 && /^  name: controlplane$/ { $0 = "  name: second" } { print }' \
    "$QUICK_START_DOC_REAL" >"$TMP_DIR/second.md"
  assert_eq "the page's second block is renamed" "1" "$(grep -c '^  name: second$' "$TMP_DIR/second.md")"
  run_qs QUICK_START_DOC="$TMP_DIR/second.md" up
  assert_eq "up exits 0" "0" "$status"
  assert_eq "the copy is the first block's ControlPlane" "controlplane" \
    "$(yq '.metadata.name' "$STATE/controlplane.yaml")"
}

@test "without yq on PATH up fails before any kubectl call" {
  # A PATH of the kubectl stub and dirname alone: /usr/bin may hold yq.
  local bin="$TMP_DIR/bin-noyq"
  mkdir -p "$bin"
  cp "$STUB_DIR/bin/kubectl" "$bin/kubectl"
  ln -sf "$(command -v dirname)" "$bin/dirname"
  run env PATH="$bin" STATE_DIR="$TMP_DIR/state-noyq" \
    "$BASH" "$QS_SH" up
  assert_eq "up exits 1" "1" "$status"
  assert_contains "naming yq" "$output" "ERROR: yq is not on PATH"
  assert_eq "and calls no kubectl" "" "$(stub_calls)"
}

@test "a timeout that is not a whole number fails before any kubectl call" {
  skip_without_yq

  run_qs OVN_TIMEOUT=abc up
  assert_eq "up exits 1" "1" "$status"
  assert_contains "naming the knob" "$output" "ERROR: OVN_TIMEOUT is 'abc', expected a whole number"
  assert_eq "and calls no kubectl" "" "$(stub_calls)"
}

@test "a failing OVNCentral wait stops at ovn" {
  skip_without_yq

  run_qs STUB_FAIL_WAIT_OVN=1 up
  assert_eq "up exits 1" "1" "$status"
  assert_contains "with the stage and the command" "$output" \
    "ERROR: ovn: kubectl wait ovncentral/controlplane-ovn"
  assert_eq "stage reads ovn" "ovn" "$(stage)"
  assert_eq "the ControlPlane is never applied" "" "$(stub_calls_matching 'controlplane.yaml$')"
}

@test "a failing ControlPlane apply stops at apply" {
  skip_without_yq

  run_qs STUB_FAIL_APPLY_CP=1 up
  assert_eq "up exits 1" "1" "$status"
  assert_contains "with the stage" "$output" "ERROR: apply: kubectl apply -f $STATE/controlplane.yaml failed (exit 1)"
  assert_contains "below kubectl's own message" "$output" "admission webhook denied the request"
  assert_eq "the MariaDB is never waited for" "" "$(stub_calls_matching 'mariadb')"
}

@test "the MariaDB wait times out, or waits for Ready once the MariaDB exists" {
  skip_without_yq

  run_qs STUB_MARIADB_NEVER=1 MARIADB_TIMEOUT=2 up
  assert_eq "a MariaDB that never appears exits 1" "1" "$status"
  assert_contains "naming the stage and the budget" "$output" \
    "ERROR: mariadb: kubectl wait --for=create mariadb/openstack-db -n openstack --timeout=2s failed (exit 1)"
  assert_contains "below kubectl's own message" "$output" "error: timed out waiting for the condition"
  assert_eq "the onboarding never runs" "" "$(stub_calls_matching '^onboard')"

  run_qs MARIADB_TIMEOUT=300 up
  assert_eq "a MariaDB that appears lets up finish" "0" "$status"
  assert_eq "the wait for its creation gets the whole budget" \
    "kubectl wait --for=create mariadb/openstack-db -n openstack --timeout=300s" \
    "$(stub_calls_matching '^kubectl wait --for=create')"
  assert_eq "then waited for, and the rest ran" \
    "kubectl wait mariadb/openstack-db
kubectl get secret
onboard openstack controlplane
kubectl wait controlplane/controlplane" "$(call_heads | sed -n '5,$p')"
}

@test "the MariaDB Ready wait gets what is left of the budget, at least 1s" {
  skip_without_yq

  local left
  run_qs STUB_CREATE_SLEEP=1 MARIADB_TIMEOUT=300 up
  assert_eq "up exits 0" "0" "$status"
  left="$(sed -n 's/^kubectl wait mariadb\/openstack-db -n openstack --for=condition=Ready --timeout=\([0-9]*\)s$/\1/p' "$STUB_DIR/calls.log")"
  assert_gte "the Ready wait gets what the creation left" "${left:-0}" 250
  assert_gte "and no more" 299 "${left:-1000}"

  run_qs MARIADB_TIMEOUT=0 up
  assert_contains "a spent budget leaves the Ready wait 1s" "$(stub_calls)" \
    "kubectl wait mariadb/openstack-db -n openstack --for=condition=Ready --timeout=1s"

  run_qs STUB_FAIL_WAIT_MARIADB=1 up
  assert_eq "a MariaDB that never becomes Ready exits 1" "1" "$status"
  assert_contains "with the stage and the command" "$output" \
    "ERROR: mariadb: kubectl wait mariadb/openstack-db -n openstack --for=condition=Ready"
  assert_eq "stage reads mariadb" "mariadb" "$(stage)"
  assert_eq "the onboarding never runs" "" "$(stub_calls_matching '^onboard')"
}

@test "a failed Secret read and a Secret without root_token stop before the onboarding" {
  skip_without_yq

  run_qs STUB_SECRET_FAIL=1 up
  assert_eq "a failed read exits 1" "1" "$status"
  assert_contains "naming the Secret" "$output" "ERROR: cannot read Secret shared-services/openbao-init-keys"
  assert_eq "the onboarding never runs" "" "$(stub_calls_matching '^onboard')"

  run_qs STUB_INIT_OUTPUT='{"unseal_keys_b64":["k1"]}' up
  assert_eq "a Secret without root_token exits 1" "1" "$status"
  assert_contains "saying so" "$output" \
    "ERROR: Secret shared-services/openbao-init-keys carries no root_token"
  assert_eq "the onboarding never runs" "" "$(stub_calls_matching '^onboard')"
}

@test "the token reaches the onboarding in BAO_TOKEN and nowhere else" {
  skip_without_yq

  run_qs up
  assert_eq "the onboarding sees the token in BAO_TOKEN" "$STUB_TOKEN" "$(cat "$ONBOARD_ENV_LOG" 2>/dev/null)"
  assert_eq "its arguments are the namespace and the name alone" \
    "onboard openstack controlplane" "$(stub_calls_matching '^onboard')"
  assert_not_contains "no logged call carries the token" "$(stub_calls)" "$STUB_TOKEN"
  assert_not_contains "the output of up does not carry the token" "$output" "$STUB_TOKEN"
  assert_eq "BAO_TOKEN is unset before the ControlPlane wait" "BAO_TOKEN=" "$(cat "$WAIT_ENV_LOG")"
}

@test "a failing onboarding stops at onboard" {
  skip_without_yq

  run_qs STUB_ONBOARD_RC=3 up
  assert_eq "up exits 1" "1" "$status"
  assert_contains "naming the script and its exit" "$output" \
    "ERROR: onboard: $ONBOARD_STUB openstack controlplane failed (exit 3)"
  assert_eq "stage reads onboard" "onboard" "$(stage)"
  assert_eq "the ControlPlane wait never runs" "" "$(stub_calls_matching 'wait controlplane')"
}

@test "a failing ControlPlane wait stops at ready" {
  skip_without_yq

  run_qs STUB_FAIL_WAIT_CP=1 up
  assert_eq "up exits 1" "1" "$status"
  assert_contains "with the stage and the command" "$output" \
    "ERROR: ready: kubectl wait controlplane/controlplane"
  assert_eq "stage reads ready" "ready" "$(stage)"
}

@test "summary writes the stage, the conditions and placeholders, and exits 0" {
  run_qs summary "$TMP_DIR/s1/summary.md"
  local s1="$TMP_DIR/s1/summary.md"
  assert_eq "summary exits 0" "0" "$status"
  assert_file_contains_fixed "without a stage file the stage is deploy-infra" "$s1" 'Stage: `deploy-infra`'
  assert_eq "it reads no Secret" "" "$(stub_calls_matching 'secret')"

  mkdir -p "$TMP_DIR/state-ready"
  echo ready >"$TMP_DIR/state-ready/stage"
  local s2="$TMP_DIR/s2/new/dir/summary.md"
  run_qs STATE_DIR="$TMP_DIR/state-ready" summary "$s2"
  assert_eq "summary into a missing directory exits 0" "0" "$status"
  assert_file_contains_fixed "the stage is ready" "$s2" 'Stage: `ready`'
  assert_file_contains_fixed "the first condition is a row" "$s2" \
    '| KeystoneReady | True | Ready | `Keystone is Ready` |'
  assert_file_contains_fixed "a backtick in a message cannot close its code span" "$s2" \
    "| GlanceReady | False | Failed | \`run 'kubectl describe' now\` |"
  assert_file_contains_fixed "the last keeps its row, with | escaped and the newline gone" "$s2" \
    '| Ready | False | NovaNotReady | `waiting for a\|b next` |'
  assert_file_contains_fixed "the OVNCentral's Ready is a row" "$s2" \
    '| controlplane-ovn | True | Ready | `all databases up` |'
  assert_file_contains_fixed "the HelmReleases are listed" "$s2" 'c5c3-system   c5c3-operator  True'
  assert_file_contains_fixed "the Flux sources are listed" "$s2" 'gitrepository/k-orc    True'

  run_qs STUB_ALL_FAIL=1 summary "$TMP_DIR/s3/summary.md"
  assert_eq "with every read failing summary still exits 0" "0" "$status"
  assert_eq "and writes a placeholder for each of the four reads" "4" \
    "$(grep -c '^(unavailable: error: stub: connection refused)$' "$TMP_DIR/s3/summary.md")"
}

@test "summary says so for no conditions, no OVNCentral and output jq cannot read" {
  local s4="$TMP_DIR/s4/summary.md" s5="$TMP_DIR/s5/summary.md"
  run_qs CP_JSON='{"metadata":{"name":"controlplane"}}' OVN_JSON='{"items":[]}' summary "$s4"
  assert_eq "summary exits 0" "0" "$status"
  assert_file_contains_fixed "a ControlPlane without status says so" "$s4" '(no conditions)'
  assert_file_contains_fixed "no OVNCentral says so" "$s4" '(no OVNCentral in openstack)'

  run_qs OVN_JSON='{"items":[{"metadata":{"name":"controlplane-ovn"}}]}' summary "$s4"
  assert_file_contains_fixed "an OVNCentral without Ready gets empty cells" "$s4" \
    '| controlplane-ovn |  |  |  |'

  run_qs CP_JSON='not json' summary "$s5"
  assert_eq "output jq cannot read still exits 0" "0" "$status"
  assert_eq "and gives the one placeholder, for the conditions" "1" "$(grep -c '^(unavailable: ' "$s5")"
  assert_file_contains_fixed "while the OVNCentral keeps its row" "$s5" \
    '| controlplane-ovn | True | Ready | `all databases up` |'
}

@test "summary reads the stage from _output/flux-path, where the workflow's up writes it" {
  local wd="$TMP_DIR/wd"
  mkdir -p "$wd/_output/flux-path"
  echo ready >"$wd/_output/flux-path/stage"
  cd "$wd"
  run with_stubs bash "$QS_SH" summary _output/flux-path/summary.md
  assert_eq "summary exits 0" "0" "$status"
  assert_file_contains_fixed "the stage comes from the default directory" \
    "$wd/_output/flux-path/summary.md" 'Stage: `ready`'
}

@test "usage errors exit 2, and the script is executable and never traces" {
  run_qs
  assert_eq "no argument exits 2" "2" "$status"
  assert_contains "with the usage line" "$output" "usage: hack/ci-quick-start-controlplane.sh up | summary <file>"
  run_qs bogus
  assert_eq "an unknown subcommand exits 2" "2" "$status"
  run_qs summary
  assert_eq "summary without a file exits 2" "2" "$status"

  if [ -x "$QS_SH" ]; then
    assert_eq "the script is executable" "yes" "yes"
  else
    assert_eq "the script is executable" "yes" "no"
  fi
  assert_file_not_matches "it never sets -x" "$QS_SH" '^[[:space:]]*set -[a-z]*x'
  assert_file_not_matches "it never sets -o xtrace" "$QS_SH" 'xtrace'
}
