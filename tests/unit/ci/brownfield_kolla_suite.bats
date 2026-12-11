#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the manifests of the brownfield Kolla suite, tests/e2e-brownfield-kolla/
# (#1951), which only the e2e-brownfield-kolla job runs:
#   - the Test has the six steps seed, load-start, adopt, register, teardown
#     and load-verify in that order, every script runs bash, and steps 3 to 6
#     carry a catch that writes load.log through keep_load_log of lib.sh;
#   - the seed step reads target.env as data, refuses a missing file, a
#     missing password and another VIP before it creates a Secret, and takes
#     the inventory of the Kolla-Ansible Keystone; the teardown step takes
#     the inventory at its end; the load-verify step judges the load into
#     KOLLA_OUT and then compares the two inventories, a difference fails
#     it with the load's verdict written, and a load log it cannot read
#     fails it with the inventories compared;
#   - the helpers of lib.sh, against a stub kubectl: wait_job ends on either
#     terminal condition of a Job, wait_gone counts only an answer without
#     the object as gone, capture_inventory runs the inventory Job afresh and
#     refuses an empty listing, and keep_load_log writes the load's log;
#   - the inventory Job prints every kind it lists as "@ <kind>: <row>" and
#     fails on a failed listing;
#   - the ControlPlane adopts the Kolla-Ansible Keystone at the VIP of
#     hack/ci-kolla-deploy.sh with its admin in Default, on release 2026.1;
#   - the seed Job, the inventory Job and the load pod take every password
#     and secret through secretKeyRef, and a copy with a literal value fails
#     that check;
#   - the seed Job creates each kind of identity data #1946 lists;
#   - every manifest lives in the namespace brownfield-kolla;
#   - the suite's scripts pass shellcheck.
#
# The checks read the files with mikefarah yq; nothing here runs a cluster.
# The scripts that run do so with the stubs of tests/lib/bats/stubs.bash first
# on PATH.
#
# Usage: bin/bats tests/unit/ci/brownfield_kolla_suite.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SUITE="$PROJECT_ROOT/tests/e2e-brownfield-kolla"
TEST_YAML="$SUITE/chainsaw-test.yaml"
SEED_JOB="$SUITE/00-seed-job.yaml"
LOAD_POD="$SUITE/01-load-pod.yaml"
INVENTORY_JOB="$SUITE/06-inventory-job.yaml"
CONTROLPLANE="$SUITE/02-controlplane-kolla.yaml"
DEPLOY_SH="$PROJECT_ROOT/hack/ci-kolla-deploy.sh"

setup() {
  require_tool yq
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# step_script <step> <try|catch> — the content of the step's first script.
step_script() {
  yq ".spec.steps[] | select(.name == \"$1\") | .$2[0].script.content" "$TEST_YAML"
}

# run_lib <shell code> — run the code in the suite directory with lib.sh
# sourced, NS=brownfield-kolla, the strict mode of the steps and the stubs
# first on PATH; $output and $status hold the result.
run_lib() {
  run with_stubs bash -c 'set -euo pipefail; cd "$1"; NS=brownfield-kolla; . ./lib.sh; eval "$2"' \
    _ "$SUITE" "$1"
}

# secret_leaks <file> — one line per way the workload of the manifest could
# carry a password or a secret other than through secretKeyRef: an env entry
# named *PASSWORD* or *SECRET* with a literal value or without a
# secretKeyRef, and a --password or --secret flag in command or args whose
# value is no variable.
secret_leaks() {
  local spec='(.spec.template.spec // .spec).containers[]'
  yq "$spec | .env[]? | select(.name | test(\"PASSWORD|SECRET\")) |
      select(has(\"value\") or (.valueFrom.secretKeyRef.name // \"\") == \"\") |
      \"env \" + .name" "$1"
  yq "$spec | (.command // []) + (.args // []) | join(\" \")" "$1" |
    grep -oE -- '--(password|secret)[= ]+[^ \\]+' | grep -vE -- '--(password|secret)[= ]+"\$\{[A-Z_]+\}"' |
    sed 's/^/flag /' || true
}

# ---------------------------------------------------------------------------
# The Test
# ---------------------------------------------------------------------------

@test "the Test has the six steps in order, each running bash" {
  assert_eq "the Test" "brownfield-kolla" "$(yq '.metadata.name' "$TEST_YAML")"
  assert_eq "the namespace" "brownfield-kolla" "$(yq '.spec.namespace' "$TEST_YAML")"
  assert_eq "the timeouts" "5m 30m" "$(yq '.spec.timeouts.assert + " " + .spec.timeouts.exec' "$TEST_YAML")"
  assert_eq "the steps" "seed
load-start
adopt
register
teardown
load-verify" "$(yq '.spec.steps[].name' "$TEST_YAML")"
  soft assert_eq "every script runs bash" "" \
    "$(yq '.. | select(tag == "!!map" and has("script")) | .script | select(.shell != "bash") | .content' "$TEST_YAML")"
  local step
  for step in seed load-start adopt register teardown load-verify; do
    soft assert_starts_with "$step: strict mode" "$(step_script "$step" try)" "set -euo pipefail"
  done
}

@test "steps 3 to 6 carry a catch that writes load.log, steps 1 and 2 none" {
  local step
  for step in adopt register teardown load-verify; do
    soft assert_eq "$step: the catch keeps the load log" "NS=brownfield-kolla
. ./lib.sh
keep_load_log" "$(step_script "$step" catch | grep -v '^#')"
  done
  for step in seed load-start; do
    soft assert_eq "$step: no catch" "null" \
      "$(yq ".spec.steps[] | select(.name == \"$step\") | .catch" "$TEST_YAML")"
  done
}

@test "seed reads target.env as data and creates both Secrets from files" {
  local script
  script="$(step_script seed try)"
  soft assert_contains "the missing file" "$script" 'ERROR: ${file} is missing; run hack/ci-kolla-deploy.sh first'
  soft assert_contains "the missing password" "$script" 'ERROR: ${file} holds no KOLLA_ADMIN_PASSWORD'
  soft assert_contains "the VIP" "$script" \
    "ERROR: target.env names the VIP \${vip}, the suite's manifests name \${SUITE_VIP}"
  soft assert_not_contains "never sources target.env" "$script" 'source "$file"'
  soft assert_not_contains "never dot-sources target.env" "$script" '. "$file"'
  soft assert_contains "fresh values" "$script" 'openssl rand -hex 16'
  soft assert_contains "kolla-seed from files" "$script" \
    '--from-file=app-credential-secret="$work/app-credential-secret"'
  soft assert_contains "kolla-admin-password from a file" "$script" \
    '--from-file=password="$work/admin-password"'
  soft assert_contains "the seed Job" "$script" 'wait_job kolla-seed 300'
  assert_before "the inventory before follows the seed" \
    "$(grep -nF 'wait_job kolla-seed 300' <<<"$script" | cut -d: -f1)" \
    "$(grep -nF 'capture_inventory "${KOLLA_OUT}/inventory-before.txt"' <<<"$script" | cut -d: -f1)"
  soft assert_eq "the suite's VIP is the deploy script's" \
    "SUITE_VIP=$(sed -n 's/^VIP=//p' "$DEPLOY_SH")" "$(grep -o 'SUITE_VIP=[0-9.]*' <<<"$script")"
}

@test "load-start waits for the three READY lines and load-verify judges the load" {
  local start verify
  start="$(step_script load-start try)"
  soft assert_contains "the ConfigMap" "$start" 'kubectl create configmap brownfield-load -n "$NS" --from-file=load.py=load.py'
  soft assert_contains "the 120 s wait" "$start" 'deadline=$(( $(date +%s) + 120 ))'
  soft assert_contains "the three streams" "$start" 'for stream in password appcred validate; do'
  soft assert_contains "a pod that ends first" "$start" 'Succeeded | Failed)'
  verify="$(step_script load-verify try)"
  soft assert_contains "the stop file" "$verify" '/tmp/load.stop'
  soft assert_contains "the evaluation" "$verify" \
    'python3 load.py evaluate --log "${KOLLA_OUT}/load.log" --summary "${KOLLA_OUT}/load.tsv"'
}

@test "adopt asserts the conditions and the five imports, four resolved" {
  local script
  script="$(step_script adopt try)"
  soft assert_contains "Ready within 900 s" "$script" 'deadline=$(( $(date +%s) + 900 ))'
  soft assert_contains "ExternallyManaged" "$script" \
    'for ct in InfrastructureReady DBCredentialsReady AdminPasswordReady KeystoneReady; do'
  soft assert_contains "the minted credential" "$script" '"ApplicationCredentialMinted"'
  soft assert_contains "the catalog" "$script" '"CatalogImported"'
  soft assert_contains "the four resolved imports" "$script" \
    "want='[\"controlplane-kolla-identity-endpoint-internal\",\"controlplane-kolla-identity-endpoint-public\",\"controlplane-kolla-identity-service\",\"controlplane-kolla-region\"]'"
  soft assert_contains "five imports, four resolved" "$script" \
    '[ "$total" = "5" ] && [ "$nres" = "4" ]'
  soft assert_contains "the Region id" "$script" '"Region import id" "RegionOne"'
  soft assert_contains "the verify Job" "$script" 'wait_job kolla-openstack-verify 300'
}

@test "teardown deletes the KeystoneService before the ControlPlane, then takes the inventory" {
  local script
  script="$(step_script teardown try)"
  assert_before "the registration goes first" \
    "$(grep -nF 'wait_gone keystoneservice nova 300' <<<"$script" | cut -d: -f1)" \
    "$(grep -nF 'kubectl delete controlplane controlplane-kolla' <<<"$script" | cut -d: -f1)"
  assert_before "the inventory after follows the ControlPlane's end" \
    "$(grep -nF 'wait_gone controlplane controlplane-kolla 300' <<<"$script" | cut -d: -f1)" \
    "$(grep -nF 'capture_inventory "${KOLLA_OUT}/inventory-after.txt"' <<<"$script" | cut -d: -f1)"
  # A failed step ends the test, so a comparison here would skip load-verify.
  soft assert_not_contains "the comparison waits for load-verify" "$script" 'diff '
}

@test "load-verify judges the load before the inventory and fails on either" {
  require_tool python3
  local script="$BATS_TEST_TMPDIR/load-verify.sh"
  step_script load-verify try >"$script"
  stub_on sleep '*'
  stub_on kubectl '*'
  record() { printf '{"s": "%s", "op": "login", "ok": %s}' "$1" "$2"; }
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  mkdir -p "$KOLLA_OUT"
  printf 'user: u1 admin\n' >"$KOLLA_OUT/inventory-before.txt"

  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out "$(printf '%s\n' \
    "$(record password true)" "$(record appcred true)" "$(record validate true)" DONE)"
  printf 'project: p9 service-nova\nuser: u1 admin\n' >"$KOLLA_OUT/inventory-after.txt"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "a row left behind: exit 1" "1" "$status"
  soft assert_contains "a row left behind: the row" "$output" "> project: p9 service-nova"
  soft assert_contains "a row left behind: the message" "$output" \
    "ERROR: the Kolla-Ansible Keystone holds other rows than before the adoption (<: before, >: after)"
  soft assert_eq "a row left behind: the load's verdict" \
    "$(printf '%s\t1\t0\n' password appcred validate)" "$(cat "$KOLLA_OUT/load.tsv" 2>&1)"

  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out "$(printf '%s\n' \
    "$(record password true)" "$(record appcred false)" "$(record validate true)" DONE)"
  cp "$KOLLA_OUT/inventory-before.txt" "$KOLLA_OUT/inventory-after.txt"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "a failed request: exit 1" "1" "$status"
  soft assert_contains "a failed request: the FAIL line" "$output" "FAIL: stream appcred: 1 failed record(s)"
  soft assert_contains "a failed request: the inventory is compared" "$output" \
    "OK: the Kolla-Ansible Keystone holds the rows it held before the adoption."

  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out "$(printf '%s\n' \
    "$(record password true)" "$(record appcred true)" "$(record validate true)" DONE)"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "both hold: exit 0" "0" "$status"

  # An evicted load pod: no log, and the wait for DONE ends at its first
  # look at the clock.
  stub_clock 100
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --rc 1 --err 'pods "brownfield-load" not found'
  printf 'project: p9 service-nova\nuser: u1 admin\n' >"$KOLLA_OUT/inventory-after.txt"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "no log: exit 1" "1" "$status"
  soft assert_contains "no log: the message" "$output" "ERROR: the log of the load pod could not be read"
  soft assert_contains "no log: the inventory is compared" "$output" \
    "ERROR: the Kolla-Ansible Keystone holds other rows than before the adoption (<: before, >: after)"
  soft assert_contains "no log: the row" "$output" "> project: p9 service-nova"
}

@test "seed refuses a missing target.env, a missing password and another VIP before any Secret" {
  local script="$BATS_TEST_TMPDIR/seed.sh"
  step_script seed try >"$script"
  stub_on kubectl '*'
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out" KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  mkdir -p "$KOLLA_WORK"

  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "no target.env: exit 1" "1" "$status"
  soft assert_contains "no target.env: the message" "$output" \
    "ERROR: ${KOLLA_WORK}/target.env is missing; run hack/ci-kolla-deploy.sh first"

  printf 'KOLLA_VIP=198.18.0.250\nKOLLA_ADMIN_PASSWORD=\n' >"$KOLLA_WORK/target.env"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "no password: exit 1" "1" "$status"
  soft assert_contains "no password: the message" "$output" \
    "ERROR: ${KOLLA_WORK}/target.env holds no KOLLA_ADMIN_PASSWORD"

  # The last line has no newline and is read all the same.
  printf 'KOLLA_VIP=198.18.0.99\nKOLLA_ADMIN_PASSWORD=pw' >"$KOLLA_WORK/target.env"
  run with_stubs bash -c 'cd "$1" && bash "$2"' _ "$SUITE" "$script"
  soft assert_eq "another VIP: exit 1" "1" "$status"
  soft assert_contains "another VIP: the message" "$output" \
    "ERROR: target.env names the VIP 198.18.0.99, the suite's manifests name 198.18.0.250"

  assert_eq "no refusal reached kubectl" "" "$(stub_calls kubectl)"
}

# ---------------------------------------------------------------------------
# lib.sh
# ---------------------------------------------------------------------------

@test "wait_job ends on Complete and on Failed with the Job's log, and at its deadline" {
  stub_on sleep '*'
  stub_clock 100
  stub_on kubectl 'get job *' --out-raw ''
  stub_on kubectl 'logs -n brownfield-kolla job/*' --exec 'echo "the log of $4"'
  stub_on kubectl 'get job done *Complete*' --out-raw 'True'
  stub_on kubectl 'get job broken *Failed*' --out-raw 'True'

  run_lib 'wait_job done 300'
  soft assert_eq "Complete: 0" "0" "$status"
  soft assert_contains "Complete: the log" "$output" "the log of job/done"
  soft assert_contains "Complete: the message" "$output" "OK: job/done completed"

  run_lib 'wait_job broken 300'
  soft assert_eq "Failed: 1" "1" "$status"
  soft assert_contains "Failed: the log" "$output" "the log of job/broken"
  soft assert_contains "Failed: the message" "$output" "ERROR: job/broken failed"

  run_lib 'wait_job stuck 300'
  soft assert_eq "neither: 1" "1" "$status"
  soft assert_contains "neither: the log" "$output" "the log of job/stuck"
  soft assert_contains "neither: the message" "$output" \
    "ERROR: job/stuck neither completed nor failed within 300s"
}

@test "wait_gone counts only an answer without the object as gone" {
  stub_on sleep '*'
  stub_clock 100
  local get='get controlplane controlplane-kolla -n brownfield-kolla --ignore-not-found -o name'

  stub_on kubectl "$get" --out ''
  stub_on kubectl "$get" --rc 1 --err 'The connection to the server 127.0.0.1:6443 was refused' --times 1
  run_lib 'wait_gone controlplane controlplane-kolla 300'
  soft assert_eq "an error, then no object: 0" "0" "$status"
  soft assert_contains "the error is printed" "$output" "was refused"
  soft assert_contains "then the object is gone" "$output" "OK: controlplane/controlplane-kolla is gone"

  stub_on kubectl "$get" --rc 1 --err 'The connection to the server 127.0.0.1:6443 was refused'
  run_lib 'wait_gone controlplane controlplane-kolla 300'
  soft assert_eq "errors until the deadline: 1" "1" "$status"
  soft assert_not_contains "an error is never gone" "$output" "OK: controlplane/controlplane-kolla is gone"
  soft assert_contains "the deadline" "$output" \
    "ERROR: controlplane/controlplane-kolla is not gone after 300s"

  stub_on kubectl "$get" --out 'controlplane.c5c3.io/controlplane-kolla'
  run_lib 'wait_gone controlplane controlplane-kolla 300'
  soft assert_eq "the object stays: 1" "1" "$status"
  soft assert_contains "the deadline" "$output" \
    "ERROR: controlplane/controlplane-kolla is not gone after 300s"
}

@test "capture_inventory runs the inventory Job afresh and writes its rows sorted" {
  stub_on sleep '*'
  stub_clock 100
  stub_on kubectl '*'
  stub_on kubectl 'get job kolla-inventory *Complete*' --out-raw 'True'
  stub_on kubectl 'get job kolla-inventory *Failed*' --out-raw ''
  stub_on kubectl 'logs -n brownfield-kolla job/kolla-inventory*' --out "$(printf '%s\n' \
    '@ user: u2 brownfield-user' \
    'a warning of the client' \
    '@ service: s1 keystone identity' \
    '@ endpoint: e1 RegionOne keystone identity True public http://198.18.0.250:5000')"

  run_lib "capture_inventory '$BATS_TEST_TMPDIR/inventory.txt'"
  assert_eq "it returns 0" "0" "$status"
  soft assert_eq "the rows, sorted, without the prefix and the other lines" \
    "endpoint: e1 RegionOne keystone identity True public http://198.18.0.250:5000
service: s1 keystone identity
user: u2 brownfield-user" "$(cat "$BATS_TEST_TMPDIR/inventory.txt")"
  # A Job left from the capture before would answer with that capture's log.
  soft assert_before "the Job of the capture before goes first" \
    "$(stub_calls kubectl | grep -nxF 'delete job kolla-inventory -n brownfield-kolla --ignore-not-found' | cut -d: -f1)" \
    "$(stub_calls kubectl | grep -nxF 'apply -f 06-inventory-job.yaml' | cut -d: -f1)"

  stub_on kubectl 'logs -n brownfield-kolla job/kolla-inventory*' --out 'a warning of the client'
  run_lib "capture_inventory '$BATS_TEST_TMPDIR/empty.txt'"
  soft assert_eq "no row: 1" "1" "$status"
  soft assert_contains "no row: the message" "$output" "ERROR: the Job kolla-inventory listed no row"
}

@test "keep_load_log writes the load's log into KOLLA_OUT and only warns without one" {
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --out 'READY password'
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  run_lib 'keep_load_log'
  soft assert_eq "it returns 0" "0" "$status"
  soft assert_eq "the log" "READY password" "$(cat "$KOLLA_OUT/load.log")"

  KOLLA_OUT=out
  run_lib 'keep_load_log'
  soft assert_eq "a relative KOLLA_OUT: 0" "0" "$status"
  soft assert_contains "a relative KOLLA_OUT: the warning" "$output" \
    "WARN: KOLLA_OUT is no absolute path; the load log is not kept"

  KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  stub_on kubectl 'logs brownfield-load -n brownfield-kolla' --rc 1 --err 'pods "brownfield-load" not found'
  run_lib 'keep_load_log'
  soft assert_eq "no load pod: 0" "0" "$status"
  soft assert_contains "no load pod: the warning" "$output" "WARN: the load pod has no log to keep"
}

# ---------------------------------------------------------------------------
# The manifests
# ---------------------------------------------------------------------------

@test "the ControlPlane adopts the Kolla-Ansible Keystone at the deploy script's VIP" {
  local vip
  vip="$(sed -n 's/^VIP=//p' "$DEPLOY_SH")"
  assert_not_empty "the deploy script names a VIP" "$vip"
  soft assert_eq "the name" "controlplane-kolla" "$(yq '.metadata.name' "$CONTROLPLANE")"
  soft assert_eq "the release" '"2026.1"' "$(yq '.spec.openStackRelease | to_json' "$CONTROLPLANE")"
  soft assert_eq "the mode" "External" "$(yq '.spec.services.keystone.mode' "$CONTROLPLANE")"
  soft assert_eq "the auth URL" "http://198.18.0.250:5000/v3" \
    "$(yq '.spec.services.keystone.external.authURL' "$CONTROLPLANE")"
  soft assert_eq "the auth URL's host is the VIP" "$vip" \
    "$(yq '.spec.services.keystone.external.authURL' "$CONTROLPLANE" | sed -E 's#^http://([^:/]+).*#\1#')"
  soft assert_eq "the admin" "admin admin Default" \
    "$(yq '.spec.korc.adminCredential | .userName + " " + .projectName + " " + .domainName' "$CONTROLPLANE")"
  soft assert_eq "the password Secret" "kolla-admin-password password" \
    "$(yq '.spec.korc.adminCredential.passwordSecretRef | .name + " " + .key' "$CONTROLPLANE")"
  soft assert_eq "the identity service" "keystone" \
    "$(yq '.spec.services.keystone.external.catalog.identityServiceName' "$CONTROLPLANE")"
}

@test "every manifest is in brownfield-kolla and every URL is the VIP" {
  local file
  for file in "$SUITE"/0*.yaml; do
    soft assert_eq "$(basename "$file"): namespace" "brownfield-kolla" "$(yq '.metadata.namespace' "$file")"
  done
  soft assert_eq "Keystone URLs name the VIP only" "" \
    "$(grep -hoE 'http://[^ "]+:5000/v3' "$SUITE"/*.yaml | sort -u | grep -vx 'http://198.18.0.250:5000/v3' || true)"
  soft assert_eq "the registration names controlplane-kolla" "controlplane-kolla" \
    "$(yq '.spec.controlPlaneRef.name' "$SUITE/04-keystoneservice-nova.yaml")"
  soft assert_eq "the registration keeps the role service" "service" \
    "$(yq '.spec.account.roles[]' "$SUITE/04-keystoneservice-nova.yaml")"
  soft assert_eq "the verify Jobs read the two credential Secrets" "k-orc-clouds-yaml nova-credentials" \
    "$(yq -N '.spec.template.spec.volumes[0].secret.secretName' "$SUITE/03-openstack-verify-job.yaml" "$SUITE/05-nova-verify-job.yaml" | xargs)"
  soft assert_eq "every workload runs the Tempest image" "ghcr.io/c5c3/tempest:2026.1" \
    "$(yq -N '(.spec.template.spec // .spec).containers[].image' "$SUITE"/0[01356]-*.yaml | sort -u)"
}

@test "the seed Job, the inventory Job and the load pod take every password and secret through secretKeyRef" {
  soft assert_eq "the seed Job" "" "$(secret_leaks "$SEED_JOB")"
  soft assert_eq "the inventory Job" "" "$(secret_leaks "$INVENTORY_JOB")"
  soft assert_eq "the load pod" "" "$(secret_leaks "$LOAD_POD")"
  soft assert_eq "the inventory Job's secret env" "OS_PASSWORD=kolla-seed/admin-password" \
    "$(yq '.spec.template.spec.containers[0].env[] | select(.valueFrom) | .name + "=" + .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key' "$INVENTORY_JOB" | xargs)"
  soft assert_eq "the seed Job's secret env" \
    "OS_PASSWORD=kolla-seed/admin-password USER_PASSWORD=kolla-seed/user-password TRUSTEE_PASSWORD=kolla-seed/trustee-password APP_CREDENTIAL_SECRET=kolla-seed/app-credential-secret" \
    "$(yq '.spec.template.spec.containers[0].env[] | select(.valueFrom) | .name + "=" + .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key' "$SEED_JOB" | xargs)"
  soft assert_eq "the load pod's secret env" \
    "LOAD_PASSWORD=kolla-seed/user-password LOAD_APP_CREDENTIAL_SECRET=kolla-seed/app-credential-secret" \
    "$(yq '.spec.containers[0].env[] | .name + "=" + .valueFrom.secretKeyRef.name + "/" + .valueFrom.secretKeyRef.key' "$LOAD_POD" | xargs)"
}

@test "a copy with a literal password or secret fails the secretKeyRef check" {
  local copy="$BATS_TEST_TMPDIR/seed.yaml"
  yq '(.spec.template.spec.containers[0].env[] | select(.name == "USER_PASSWORD")) = {"name": "USER_PASSWORD", "value": "hunter2"}' \
    "$SEED_JOB" >"$copy"
  soft assert_eq "a literal env value" "env USER_PASSWORD" "$(secret_leaks "$copy")"

  sed 's/--secret "${APP_CREDENTIAL_SECRET}"/--secret hunter2/' "$SEED_JOB" >"$copy"
  soft assert_eq "a literal flag value" "flag --secret hunter2" "$(secret_leaks "$copy")"

  copy="$BATS_TEST_TMPDIR/load.yaml"
  yq '.spec.containers[0].args = ["--password", "hunter2"]' "$LOAD_POD" >"$copy"
  soft assert_eq "a literal argument" "flag --password hunter2" "$(secret_leaks "$copy")"
}

@test "the seed Job creates each kind of identity data" {
  local script
  script="$(yq '.spec.template.spec.containers[0].args[0]' "$SEED_JOB")"
  soft assert_contains "the domain" "$script" \
    'domain="$(openstack domain create --or-show -f value -c id brownfield)"'
  soft assert_contains "the project" "$script" 'openstack project create --or-show --domain brownfield brownfield-app'
  soft assert_contains "the user" "$script" '--password "${USER_PASSWORD}" brownfield-user'
  soft assert_contains "the trustee" "$script" '--password "${TRUSTEE_PASSWORD}" brownfield-trustee'
  soft assert_contains "the group" "$script" \
    'openstack group create --or-show --domain "${domain}" brownfield-group'
  soft assert_contains "the membership" "$script" 'brownfield-group brownfield-user'
  soft assert_contains "the user's role" "$script" '--project brownfield-app --project-domain brownfield member'
  soft assert_contains "the group's role" "$script" '--project brownfield-app --project-domain brownfield reader'
  soft assert_contains "the EC2 credential" "$script" 'as_user ec2 credentials create'
  soft assert_contains "the application credential" "$script" \
    '--secret "${APP_CREDENTIAL_SECRET}" brownfield-load'
  soft assert_contains "the trust" "$script" \
    'as_user trust create --project "${project}" --role "${member}"'
  local kind
  for kind in domain project "user brownfield-user" "user brownfield-trustee" "group brownfield-group" '"group member"' \
    '"user role assignment"' '"group role assignment"' '"EC2 credential on"' '"application credential"'; do
    soft assert_contains "the read-back of $kind" "$script" "check $kind"
  done
  soft assert_contains "the read-back of the trust" "$script" 'as_user trust show "${trust}"'
}

@test "the inventory Job lists every kind as admin, once, one prefixed line per row" {
  soft assert_eq "the Job" "kolla-inventory" "$(yq '.metadata.name' "$INVENTORY_JOB")"
  soft assert_eq "no retry" "0" "$(yq '.spec.backoffLimit' "$INVENTORY_JOB")"
  soft assert_eq "as admin in project admin, domain Default" "admin Default admin Default" \
    "$(yq '.spec.template.spec.containers[0].env[] | select(.name | test("^OS_(USERNAME|USER_DOMAIN_NAME|PROJECT_NAME|PROJECT_DOMAIN_NAME)$")) | .value' "$INVENTORY_JOB" | xargs)"

  local script
  script="$(yq '.spec.template.spec.containers[0].args[0]' "$INVENTORY_JOB")"
  stub_on openstack '*' --exec 'echo "id-1 the ${1} row"'
  stub_on openstack 'application credential list -f value' --out ''
  run with_stubs bash -c "$script"
  assert_eq "it exits 0" "0" "$status"
  assert_eq "one line per row, each kind once" \
    "@ service: id-1 the service row
@ endpoint: id-1 the endpoint row
@ region: id-1 the region row
@ user: id-1 the user row
@ project: id-1 the project row
@ domain: id-1 the domain row
@ role: id-1 the role row" "$output"
  soft assert_contains "the application credentials are listed too" "$(stub_calls openstack)" \
    "application credential list -f value"

  stub_on openstack 'role list -f value' --rc 1 --err 'Forbidden (HTTP 403)'
  run with_stubs bash -c "$script"
  soft assert_eq "a failed listing fails the Job" "1" "$status"
}

@test "the suite's scripts pass shellcheck" {
  require_tool shellcheck python3
  local dir="$BATS_TEST_TMPDIR/scripts" file
  mkdir -p "$dir"
  yq -o=json '[.spec.steps[] | .name as $n | ((.try // []) + (.catch // []))[] | {"name": $n, "content": .script.content}]' \
    "$TEST_YAML" | python3 -I -c '
import json, sys
for i, s in enumerate(json.load(sys.stdin)):
    name = s["name"]
    with open(f"{sys.argv[1]}/{i:02d}-{name}.sh", "w") as fh:
        fh.write("#!/bin/bash\n" + s["content"])
' "$dir"
  {
    echo '#!/bin/sh'
    yq '.spec.template.spec.containers[0].args[0]' "$SEED_JOB"
  } >"$dir/seed-job.sh"
  {
    echo '#!/bin/bash'
    yq '.spec.template.spec.containers[0].args[0]' "$INVENTORY_JOB"
  } >"$dir/inventory-job.sh"
  assert_eq "ten scripts and the two Jobs" "12" "$(find "$dir" -name '*.sh' | wc -l | tr -d ' ')"
  # From the suite directory, -x follows ./lib.sh the way a step sources it.
  for file in "$dir"/*.sh "$SUITE/lib.sh"; do
    run bash -c 'cd "$1" && shellcheck -x "$2"' _ "$SUITE" "$file"
    soft assert_eq "$(basename "$file"): shellcheck" "0" "$status"
    [ "$status" -eq 0 ] || echo "$output" >&2
  done
}
