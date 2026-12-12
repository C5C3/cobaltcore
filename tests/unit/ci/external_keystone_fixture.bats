#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the Keystone fixture of the External-mode suite,
# tests/e2e/c5c3/external-keystone/ (#1946), which only the
# e2e-external-keystone job applies:
#   - the seed Job runs the script of the brownfield Kolla leg's seed Job
#     (tests/e2e-brownfield-kolla/00-seed-job.yaml) byte for byte, and takes
#     every password and secret through secretKeyRef;
#   - every container of the fixture runs one of the three Kolla images at
#     2026.1-ubuntu-noble with imagePullPolicy IfNotPresent;
#   - keystone.conf sets a 24-hour token and no credential, policy or SQLite
#     line, and the password in its connection is keystone-password of
#     keystone-fixture-database;
#   - galera.cnf writes a row-based binary log and sets no GTID, server id or
#     log_slave_updates option, and the password in its wsrep_sst_auth is
#     root-password of keystone-fixture-database;
#   - the bootstrap passes the internal URL, the public URL and RegionOne, and
#     no manifest of the suite passes an admin URL;
#   - the stalled ControlPlane selects the internal row of RegionTwo, which the
#     setup Job points at keystone-unreachable, a Service that selects no pod,
#     while keystone-internal selects the Keystone pod.
#
# The checks read the files with mikefarah yq; nothing here runs a cluster.
#
# Usage: bin/bats tests/unit/ci/external_keystone_fixture.bats

load '../../lib/bats/common'

SUITE="$PROJECT_ROOT/tests/e2e/c5c3/external-keystone"
FIXTURE="$SUITE/00-fixture-keystone.yaml"
SEED_JOB="$SUITE/01-fixture-seed-job.yaml"
SETUP_JOB="$SUITE/01-fixture-catalog-setup-job.yaml"
STALLED="$SUITE/04-controlplane-stalled.yaml"
KOLLA_SEED_JOB="$PROJECT_ROOT/tests/e2e-brownfield-kolla/00-seed-job.yaml"

setup() {
  require_tool yq
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# doc <kind> <name> <file> — the document of the file with that kind and name.
doc() {
  yq "select(.kind == \"$1\" and .metadata.name == \"$2\")" "$3"
}

# config_file <secret> <key> [<file>] — a file that a Secret of the fixture
# carries in stringData.
config_file() {
  doc Secret "$1" "${3:-$FIXTURE}" | yq ".stringData[\"$2\"]"
}

# secret_env_leaks <file> — the env entries of the Job's container named
# *PASSWORD* or *SECRET* that carry a literal value or no secretKeyRef.
secret_env_leaks() {
  yq -N 'select(.kind == "Job") | .spec.template.spec.containers[0].env[] |
      select(.name | test("PASSWORD|SECRET")) |
      select(has("value") or (.valueFrom.secretKeyRef.name // "") == "") | .name' "$1"
}

# fixture_images <file> — every image the manifests name, sorted, once each.
fixture_images() {
  yq -N '.. | select(tag == "!!map" and has("image")) | .image' "$1" | LC_ALL=C sort -u
}

# pull_policy_offenders <file> — the containers whose imagePullPolicy is not
# IfNotPresent.
pull_policy_offenders() {
  yq -N '.. | select(tag == "!!map" and has("image")) | select(.imagePullPolicy != "IfNotPresent") | .name' "$1"
}

# forbidden_keystone_lines — the lines of keystone.conf on stdin that open a
# [credential] or [oslo_policy] section or name SQLite.
forbidden_keystone_lines() {
  grep -inE '^\[(credential|oslo_policy)\]|sqlite' || true
}

# forbidden_galera_lines — the lines of galera.cnf on stdin that set a GTID,
# server id or log_slave_updates option.
forbidden_galera_lines() {
  grep -nE '^[[:space:]]*(gtid|wsrep_gtid|server_id|server-id|log_slave_updates|log-slave-updates)' || true
}

# deployments_selected_by <service> [<file>] — the Deployments of the fixture
# whose pod labels carry every key of the Service's selector with the same
# value, as Kubernetes matches them, or "<no selector>" when the Service is
# missing or selects by nothing.
deployments_selected_by() {
  local file="${2:-$FIXTURE}" sel
  sel="$(doc Service "$1" "$file" | yq -o=json -I=0 '.spec.selector // {}')"
  if [ -z "$sel" ] || [ "$sel" = "{}" ]; then
    echo "<no selector>"
    return
  fi
  yq -o=json -I=0 'select(.kind == "Deployment") | {"name": .metadata.name, "labels": .spec.template.metadata.labels}' "$file" |
    jq -r --argjson sel "$sel" 'select(.labels as $l | $sel | to_entries | all(.value == $l[.key])) | .name'
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "the seed Job runs the Kolla leg's seed script and takes every password and secret through secretKeyRef" {
  local job='select(.kind == "Job") | .spec.template.spec.containers[0]' kolla
  kolla="$(yq "$job.args[0]" "$KOLLA_SEED_JOB")"
  assert_contains "the Kolla leg's seed script" "$kolla" 'echo "OK: the seed holds every kind"'
  soft assert_eq "job/keystone-fixture-seed (tests/e2e/c5c3/external-keystone/01-fixture-seed-job.yaml) runs the script of job/kolla-seed (tests/e2e-brownfield-kolla/00-seed-job.yaml)" \
    "$kolla" "$(yq "$job.args[0]" "$SEED_JOB")"
  soft assert_eq "the Job" "keystone-fixture-seed brownfield-keystone 1 Never false" \
    "$(doc Job keystone-fixture-seed "$SEED_JOB" |
      yq '[.metadata.name, .metadata.namespace, .spec.backoffLimit, .spec.template.spec.restartPolicy, .spec.template.spec.automountServiceAccountToken] | join(" ")')"
  soft assert_eq "the env names, in the order of the Kolla leg's Job" \
    "$(yq "$job.env[].name" "$KOLLA_SEED_JOB")" "$(yq "$job.env[].name" "$SEED_JOB")"
  soft assert_eq "OS_AUTH_URL" "http://keystone.brownfield-keystone.svc:5000/v3" \
    "$(yq "$job.env[] | select(.name == \"OS_AUTH_URL\") | .value" "$SEED_JOB")"
  soft assert_eq "the secret env" \
    "OS_PASSWORD=keystone-fixture-admin/password USER_PASSWORD=keystone-fixture-seed/user-password TRUSTEE_PASSWORD=keystone-fixture-seed/trustee-password APP_CREDENTIAL_SECRET=keystone-fixture-seed/app-credential-secret" \
    "$(yq "$job.env[] | select(.valueFrom) | .name + \"=\" + .valueFrom.secretKeyRef.name + \"/\" + .valueFrom.secretKeyRef.key" "$SEED_JOB" | xargs)"
  soft assert_eq "no password or secret outside a secretKeyRef" "" "$(secret_env_leaks "$SEED_JOB")"
  soft assert_eq "the keys of the Secret keystone-fixture-seed" "user-password trustee-password app-credential-secret" \
    "$(doc Secret keystone-fixture-seed "$SEED_JOB" | yq '.stringData | keys | .[]' | xargs)"

  local copy="$BATS_TEST_TMPDIR/seed.yaml"
  yq '(select(.kind == "Job") | .spec.template.spec.containers[0].env[] | select(.name == "USER_PASSWORD")) = {"name": "USER_PASSWORD", "value": "hunter2"}' \
    "$SEED_JOB" >"$copy"
  soft assert_eq "a copy with a literal password fails the secretKeyRef check" "USER_PASSWORD" "$(secret_env_leaks "$copy")"
}

@test "every fixture container runs one of the three Kolla images with imagePullPolicy IfNotPresent" {
  soft assert_eq "the images of the fixture" "quay.io/openstack.kolla/keystone:2026.1-ubuntu-noble
quay.io/openstack.kolla/mariadb-server:2026.1-ubuntu-noble
quay.io/openstack.kolla/memcached:2026.1-ubuntu-noble" "$(fixture_images "$FIXTURE")"
  soft assert_eq "the containers without imagePullPolicy IfNotPresent" "" "$(pull_policy_offenders "$FIXTURE")"

  local copy="$BATS_TEST_TMPDIR/fixture.yaml"
  yq '(select(.kind == "Deployment" and .metadata.name == "memcached") | .spec.template.spec.containers[0]) |= (.image = "memcached:latest" | del(.imagePullPolicy))' \
    "$FIXTURE" >"$copy"
  soft assert_contains "a copy with a foreign image fails the image check" "$(fixture_images "$copy")" "memcached:latest"
  soft assert_eq "a copy without a pull policy fails the pull policy check" "memcached" "$(pull_policy_offenders "$copy")"
}

@test "keystone.conf sets a 24-hour token, no credential, policy or SQLite section, and the database password" {
  local conf
  conf="$(config_file keystone-fixture-config keystone.conf)"
  soft assert_eq "the token expiration" "expiration = 86400" "$(grep -xF 'expiration = 86400' <<<"$conf")"
  soft assert_eq "the lines with [credential], [oslo_policy] or SQLite" "" "$(forbidden_keystone_lines <<<"$conf")"
  soft assert_eq "the passwords of keystone-fixture-database" "fixture_db_root_pw_0 fixture_db_keystone_pw_0" \
    "$(doc Secret keystone-fixture-database "$FIXTURE" | yq '.stringData["root-password"] + " " + .stringData["keystone-password"]')"
  soft assert_eq "the password in [database] connection equals keystone-password of keystone-fixture-database" \
    "$(doc Secret keystone-fixture-database "$FIXTURE" | yq '.stringData["keystone-password"]')" \
    "$(sed -n 's|^connection = mysql+pymysql://keystone:\([^@]*\)@.*|\1|p' <<<"$conf")"

  soft assert_eq "a file with a [credential] section and a SQLite connection fails the check" \
    "1:[credential]
2:connection = sqlite:////var/lib/keystone/keystone.db" \
    "$(printf '%s\n' '[credential]' 'connection = sqlite:////var/lib/keystone/keystone.db' '[token]' | forbidden_keystone_lines)"
}

@test "galera.cnf writes a row-based binary log with no GTID, server id or log_slave_updates option" {
  local cnf
  cnf="$(config_file mariadb-fixture-config galera.cnf)"
  soft assert_eq "the binary log" "log_bin=mysql-bin
binlog_format=ROW" "$(grep -xE 'log_bin=mysql-bin|binlog_format=ROW' <<<"$cnf")"
  soft assert_eq "the lines with a GTID, server id or log_slave_updates option" "" "$(forbidden_galera_lines <<<"$cnf")"
  soft assert_eq "the password in wsrep_sst_auth equals root-password of keystone-fixture-database" \
    "$(doc Secret keystone-fixture-database "$FIXTURE" | yq '.stringData["root-password"]')" \
    "$(sed -n 's|^wsrep_sst_auth=root:||p' <<<"$cnf")"

  soft assert_eq "a file with a GTID and a server id option fails the check" \
    "1:gtid_strict_mode=ON
2:server-id=7
4:log-slave-updates" \
    "$(printf '%s\n' 'gtid_strict_mode=ON' 'server-id=7' 'log_bin=mysql-bin' 'log-slave-updates' | forbidden_galera_lines)"
}

@test "the bootstrap passes the internal URL, the public URL and RegionOne, and no manifest passes an admin URL" {
  local ks='select(.kind == "Deployment" and .metadata.name == "keystone") | .spec.template.spec'
  soft assert_eq "the init containers of the Keystone pod, in order" "create-database db-sync fernet-setup bootstrap" \
    "$(yq "$ks.initContainers[].name" "$FIXTURE" | xargs)"
  soft assert_eq "the bootstrap call" \
    'kolla_set_configs && kolla_keystone_bootstrap admin "" admin admin http://keystone-internal.brownfield-keystone.svc:5000 http://keystone.brownfield-keystone.svc:5000 RegionOne' \
    "$(yq "$ks.initContainers[] | select(.name == \"bootstrap\") | .command[2]" "$FIXTURE")"
  soft assert_eq "the bootstrap reads the admin password from keystone-fixture-admin" \
    "OS_BOOTSTRAP_PASSWORD=keystone-fixture-admin/password" \
    "$(yq "$ks.initContainers[] | select(.name == \"bootstrap\") | .env[] | select(.valueFrom) | .name + \"=\" + .valueFrom.secretKeyRef.name + \"/\" + .valueFrom.secretKeyRef.key" "$FIXTURE")"
  soft assert_eq "the manifests that pass --bootstrap-admin-url" "" \
    "$(grep -rl -- '--bootstrap-admin-url' "$SUITE" || true)"
}

@test "the stalled ControlPlane selects the unreachable internal row of RegionTwo, and only keystone-internal reaches Keystone" {
  require_tool jq
  soft assert_eq "the region and the interface of the stalled ControlPlane" "RegionTwo internal" \
    "$(yq 'select(.kind == "ControlPlane") | .spec.region + " " + .spec.services.keystone.external.endpointType' "$STALLED")"

  # The setup Job's script with its continuation lines joined.
  local script
  script="$(yq '.spec.template.spec.containers[0].args[0]' "$SETUP_JOB" |
    awk '{ if (sub(/\\$/, "")) printf "%s", $0; else print }' | tr -s ' ')"
  soft assert_contains "the setup Job looks for the internal row of RegionTwo first" "$script" \
    'openstack endpoint list --service keystone --interface internal --region RegionTwo -f value -c ID'
  soft assert_contains "the setup Job points the internal row of RegionTwo at keystone-unreachable" "$script" \
    'openstack endpoint create --region RegionTwo keystone internal http://keystone-unreachable.brownfield-keystone.svc:5001'

  soft assert_eq "the Deployments keystone-unreachable selects" "" "$(deployments_selected_by keystone-unreachable)"
  soft assert_eq "the Deployments keystone-internal selects" "keystone" "$(deployments_selected_by keystone-internal)"
  soft assert_eq "a missing Service proves nothing" "<no selector>" "$(deployments_selected_by no-such-service)"

  # A label value that is only a prefix of the pod's label selects no pod.
  local copy="$BATS_TEST_TMPDIR/fixture.yaml"
  yq '(select(.kind == "Service" and .metadata.name == "keystone-internal") | .spec.selector["app.kubernetes.io/name"]) = "keystone"' \
    "$FIXTURE" >"$copy"
  soft assert_eq "a copy whose keystone-internal selects app.kubernetes.io/name=keystone fails the selector check" "" \
    "$(deployments_selected_by keystone-internal "$copy")"
}
