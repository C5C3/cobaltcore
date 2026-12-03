#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the OpenBao bootstrap legs a standalone Nova depends on.
#
#   - setup-auth.sh must write BOTH kubernetes/management roles, nova-api-db and
#     nova-cell-db, each bound to its own ServiceAccount name and its own
#     policy. The two roles are told apart by the SA name alone, so a role that
#     binds the other half's policy hands a Nova API generator the cell creds
#     path.
#   - each dynamic policy must grant exactly one path, its own per-tenant creds
#     path. A second path in either file widens what one leaked token reaches.
#   - the role prefix inside that path (nova-api, nova-cell) must be a shipped
#     SERVICE_TENANTS row: setup-database-tenant.sh derives the engine role name
#     from that column, so a prefix no row writes is a policy granting a path
#     that never exists.
#   - eso-tenant.hcl must grant the nova subtree, or the two kind-only shims
#     authenticate through the per-tenant store and read nothing.
#   - write-bootstrap-secrets.sh must seed TWO nova paths, one per database
#     block of a Nova, with two different SQL users, and must never rewrite an
#     existing one. A rewritten password leaves the materialized Secret naming a
#     credential the database no longer accepts.
#
# The scripts are driven with a recording kubectl stub, so nothing touches a
# cluster or an OpenBao. The stub answers the lookups each script makes on the
# way to the behavior under test and appends every invocation to a log file, so
# the assertions can check the exact arguments that reached the pod.
#
# Usage: bin/bats tests/unit/deploy/nova_openbao_bootstrap.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

AUTH_SCRIPT="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/setup-auth.sh"
SEED_SCRIPT="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/write-bootstrap-secrets.sh"
API_POLICY="$PROJECT_ROOT/deploy/bases/shared-openbao/policies/nova-api-db-dynamic.hcl"
CELL_POLICY="$PROJECT_ROOT/deploy/bases/shared-openbao/policies/nova-cell-db-dynamic.hcl"
ESO_TENANT_POLICY="$PROJECT_ROOT/deploy/bases/shared-openbao/policies/eso-tenant.hcl"

# The two standalone seeds: one per database block of a Nova. spec.database
# selects the cell credential, spec.apiDatabase the API one.
NOVA_DB_PATH="kv-v2/openstack/nova/openstack/standalone/db"
NOVA_API_DB_PATH="kv-v2/openstack/nova/openstack/standalone/api-db"

# The ACL template every per-tenant policy path is scoped by.
NS_TEMPLATE='{{identity.entity.aliases.KUBERNETES_MANAGEMENT_ACCESSOR.metadata.service_account_namespace}}'

# A typical engine map of an already-bootstrapped instance.
ENGINES='{"kv-v2/":{},"pki/":{},"database/mariadb/":{}}'

# shellcheck source=tests/lib/service_tenants.sh
source "$PROJECT_ROOT/tests/lib/service_tenants.sh"

# make_kubectl <secrets_json> <readable_kv_path>
# Declares a recording kubectl fake; stub_calls kubectl prints the argument
# string of every call. The canned answers are the ones the scripts branch on:
#
#   - `bao secrets list` returns <secrets_json>, the engine map.
#   - `bao auth list` returns an empty map, so setup-auth.sh enables its mounts
#     (the enables themselves are recorded and swallowed).
#   - `bao kv get` succeeds only for <readable_kv_path>, the existence probe
#     write_secret_if_missing reads. Every other path reports a miss the way bao
#     does ("No value found at") and is therefore seeded.
#
# Everything else (mount enables, role writes, kv puts, metadata puts) is
# recorded and answered with exit 0, so each script runs to completion.
make_kubectl() {
  local secrets_json="$1" readable_kv_path="$2"
  stub_on kubectl '*'
  stub_on kubectl '*bao secrets list*' --out-raw "$secrets_json"
  stub_on kubectl '*bao auth list*' --out-raw '{}'
  stub_on kubectl '*bao kv get*' --exec 'echo "No value found at ${!#}" >&2; exit 2'
  if [[ -n "$readable_kv_path" ]]; then
    stub_on kubectl "*bao kv get*${readable_kv_path}*" --out-raw '{"data":{"data":{}}}'
  fi
}

# make_failing_kubectl
# A recording kubectl fake whose every invocation fails: the OpenBao pod is
# unreachable.
make_failing_kubectl() {
  stub_on kubectl '*' --rc 1
}

# run_bootstrap <script>
# Runs a bootstrap script with the kubectl fake in front of PATH. Prints the
# combined stdout/stderr; returns the script's exit code. KORC_CONTROLPLANES is
# pinned so a change to the script's default identity cannot move these tests.
run_bootstrap() {
  with_stubs env BAO_TOKEN="dummy-token" KORC_CONTROLPLANES="openstack/controlplane" \
    bash "$1" 2>&1
}

# policy_path_line <policy_file>
# Prints the single `path "..." {` line of a dynamic policy.
policy_path_line() {
  grep '^path ' "$1"
}

# ---------------------------------------------------------------------------
# Test: both nova auth roles are written, each bound to its own half
# ---------------------------------------------------------------------------
@test "setup-auth.sh writes the nova-api-db and nova-cell-db roles" {
  local tmp="$BATS_TEST_TMPDIR"
  make_kubectl "$ENGINES" ""

  run run_bootstrap "$AUTH_SCRIPT"
  stub_calls kubectl >"$tmp/calls.log"
  assert_eq "the run succeeds" "0" "$status"

  local half role_call role_calls
  for half in api cell; do
    role_calls="$(grep -c "auth/kubernetes/management/role/nova-${half}-db" "$tmp/calls.log" || true)"
    role_call="$(grep "auth/kubernetes/management/role/nova-${half}-db" "$tmp/calls.log" || true)"

    soft assert_eq "the nova-${half}-db role is written exactly once" "1" "$role_calls"
    soft assert_contains "the nova-${half}-db role is an upsert on the management mount" \
      "$role_call" "bao write auth/kubernetes/management/role/nova-${half}-db"
    # The SA name is the only thing telling the two roles apart: both bind "*"
    # namespaces, so a swapped name hands one generator the other's creds path.
    soft assert_contains "the nova-${half}-db role binds its own ServiceAccount name" \
      "$role_call" "bound_service_account_names=nova-${half}-db-creds"
    soft assert_contains "the nova-${half}-db role admits any tenant namespace" \
      "$role_call" "bound_service_account_namespaces=*"
    soft assert_contains "the nova-${half}-db role binds its own dynamic policy" \
      "$role_call" "token_policies=nova-${half}-db-dynamic"
    # 72h on both TTLs: the token has to outlive the credential lease it reads.
    soft assert_contains "the nova-${half}-db token lives for 72h" \
      "$role_call" "token_ttl=72h"
    soft assert_contains "the nova-${half}-db token cannot be renewed past 72h" \
      "$role_call" "token_max_ttl=72h"
  done
}

# ---------------------------------------------------------------------------
# Test: each nova policy grants exactly its own creds path
# ---------------------------------------------------------------------------
@test "the nova dynamic policies grant exactly one creds path each" {
  local half policy path_count path_line
  for half in api cell; do
    policy="$PROJECT_ROOT/deploy/bases/shared-openbao/policies/nova-${half}-db-dynamic.hcl"
    if [[ ! -f "$policy" ]]; then
      soft fail "$policy does not exist, so the nova-${half}-db role is bound to a policy that is never written"
      continue
    fi

    path_count="$(grep -c '^path ' "$policy" || true)"
    path_line="$(policy_path_line "$policy" || true)"

    soft assert_eq "nova-${half}-db-dynamic grants a single path" "1" "$path_count"
    soft assert_eq "nova-${half}-db-dynamic grants its own per-tenant creds path" \
      "path \"database/mariadb/creds/nova-${half}-${NS_TEMPLATE}\" {" "$path_line"
    # A dynamic engine has no static password to push back, so read is all the
    # generator ever needs.
    soft assert_file_matches "nova-${half}-db-dynamic grants read and nothing more" \
      "$policy" 'capabilities = \["read"\]'
  done
}

# ---------------------------------------------------------------------------
# Test: the role prefix each policy grants is a shipped SERVICE_TENANTS row
# ---------------------------------------------------------------------------
# setup-database-tenant.sh builds the engine role name as <role>-<namespace>
# from the first column of SERVICE_TENANTS. A policy whose prefix no row carries
# grants a creds path the engine never provisions, and the generator reading it
# gets a 404 instead of a credential.
@test "the creds-path prefixes of the nova policies are SERVICE_TENANTS rows" {
  local roles
  roles="$(service_tenants_column 1)"
  assert_not_empty "the SERVICE_TENANTS role column is readable" "$roles"

  local policy prefix
  for policy in "$API_POLICY" "$CELL_POLICY"; do
    prefix="$(policy_path_line "$policy" \
      | sed -n 's|^path "database/mariadb/creds/\(.*\)-{{.*|\1|p')"
    soft assert_not_empty "$(basename "$policy") carries a creds-path prefix" "$prefix"
    if grep -qx "$prefix" <<<"$roles"; then
      check_passed "SERVICE_TENANTS ships a '$prefix' row"
    else
      soft fail "SERVICE_TENANTS ships no '$prefix' row, so $(basename "$policy") grants a path the engine never provisions"
    fi
  done
}

# ---------------------------------------------------------------------------
# Test: the per-tenant ESO identity reaches the nova subtree
# ---------------------------------------------------------------------------
# Both kind-only shims read through the namespaced openbao-tenant-store, which
# authenticates as eso-tenant. One wildcard grant covers the cell path and the
# API path, because both hang under openstack/nova/{namespace}.
@test "eso-tenant.hcl grants the nova subtree of the caller's namespace" {
  assert_file_matches "the per-tenant ESO identity may read openstack/nova/{ns}/*" \
    "$ESO_TENANT_POLICY" \
    "path \"kv-v2/data/openstack/nova/${NS_TEMPLATE}/\*\""
}

# ---------------------------------------------------------------------------
# Test: both nova paths are seeded when they are missing
# ---------------------------------------------------------------------------
# A Nova has two database blocks and each carries its own SQL user, so one seed
# cannot serve both: a brownfield Nova reads username from the Secret, and the
# API database is owned by nova_api while the cell database is owned by nova.
@test "write-bootstrap-secrets.sh seeds both nova database paths when they are missing" {
  local tmp="$BATS_TEST_TMPDIR"
  # No path is readable, so every probe reports a miss.
  make_kubectl "$ENGINES" ""

  local cell_call api_call
  run run_bootstrap "$SEED_SCRIPT"
  stub_calls kubectl >"$tmp/calls.log"
  cell_call="$(grep "bao kv put" "$tmp/calls.log" | grep "BAO_KV_PATH=$NOVA_DB_PATH" || true)"
  api_call="$(grep "bao kv put" "$tmp/calls.log" | grep "BAO_KV_PATH=$NOVA_API_DB_PATH" || true)"

  assert_eq "the run succeeds" "0" "$status"

  assert_not_empty "the cell database credential is written" "$cell_call"
  assert_contains "the cell credential names the nova SQL user" \
    "$cell_call" "username='nova'"
  assert_contains "the cell password is generated inside the pod, never on the host" \
    "$cell_call" "sys/tools/random/32"

  assert_not_empty "the API database credential is written" "$api_call"
  assert_contains "the API credential names the nova_api SQL user" \
    "$api_call" "username='nova_api'"
  assert_contains "the API password is generated inside the pod, never on the host" \
    "$api_call" "sys/tools/random/32"
}

# ---------------------------------------------------------------------------
# Test: an existing API seed is never rewritten
# ---------------------------------------------------------------------------
# The seeded password is the one the SQL user was created with. Rewriting it on
# a re-run leaves the materialized nova-api-db Secret naming a credential the
# database rejects, and the Nova API loses its database until the user is
# recreated by hand.
@test "write-bootstrap-secrets.sh never rewrites an existing nova API seed" {
  local tmp="$BATS_TEST_TMPDIR"
  # The API path is readable; every other seed path still reports a miss.
  make_kubectl "$ENGINES" "$NOVA_API_DB_PATH"

  local puts
  run run_bootstrap "$SEED_SCRIPT"
  stub_calls kubectl >"$tmp/calls.log"
  puts="$(grep "bao kv put" "$tmp/calls.log" || true)"

  assert_eq "the re-run succeeds" "0" "$status"
  assert_contains "the skip is logged for the API path" \
    "$output" "Secret '$NOVA_API_DB_PATH' already exists"
  assert_not_contains "the stored API credential is left untouched" \
    "$puts" "BAO_KV_PATH=$NOVA_API_DB_PATH"
  assert_contains "the missing cell credential is still seeded" \
    "$puts" "BAO_KV_PATH=$NOVA_DB_PATH"
}

# ---------------------------------------------------------------------------
# Test: an unreachable OpenBao aborts the seed run
# ---------------------------------------------------------------------------
# Reporting a seeded path that was never written sends the deploy on to the ESO
# shims, which then sit in SecretSyncedError with no seeded source.
@test "write-bootstrap-secrets.sh aborts when OpenBao is unreachable" {
  make_failing_kubectl

  run run_bootstrap "$SEED_SCRIPT"

  assert_nonzero_exit "the script exits non-zero" "$status"
  assert_not_contains "no cell credential is reported as written" \
    "$output" "Secret '$NOVA_DB_PATH' written."
  assert_not_contains "no API credential is reported as written" \
    "$output" "Secret '$NOVA_API_DB_PATH' written."
  assert_not_contains "the run does not report success" "$output" "=== Done ==="
}
