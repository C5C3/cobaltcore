#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the production MariaDB runs the Galera applier thread count of
# the Standard sizing profile, and that the kind overlay drops it with Galera.
# No CI job deploys the production base, so this render is CI's only check of
# the value. kustomize build deploy/bases/infrastructure runs once, and the
# test checks:
#
#   1. MariaDB/openstack-db renders spec.galera.replicaThreads as 4.
#   2. That value is a YAML integer: mariadb-operator types the field as an
#      int, and a quoted "4" is a string the API server rejects.
#   3. It equals StandardDatabaseApplierThreads in
#      operators/c5c3/api/v1alpha1/sizing_profiles.go, so the base and the
#      Standard profile stay equal.
#
# kustomize build deploy/overlays/kind/infrastructure runs second, and the
# test checks:
#
#   4. MariaDB/openstack-db renders spec.galera as exactly {"enabled":false}:
#      the single kind replica runs no Galera and carries no thread count.
#
# render (tests/lib/bats/kustomize_render.bash) skips each test without
# kustomize or yq, and fails it when the build fails or renders nothing.
#
# Usage: bin/bats tests/unit/deploy/mariadb_applier_threads.bats

load '../../lib/bats/common'
load '../../lib/bats/kustomize_render'

SIZING_PROFILES="$PROJECT_ROOT/operators/c5c3/api/v1alpha1/sizing_profiles.go"

RENDERED=""

# standard_applier_threads prints <n> from the line
# `StandardDatabaseApplierThreads int32 = <n>` in sizing_profiles.go, or
# nothing when the line is missing.
standard_applier_threads() {
  sed -nE 's/^[[:space:]]*(const[[:space:]]+)?StandardDatabaseApplierThreads int32 = ([0-9]+)$/\2/p' \
    "$SIZING_PROFILES" | head -n 1
}

# --- Checks 1 to 3: the applier threads of the production MariaDB ---
@test "MariaDB openstack/openstack-db spec.galera.replicaThreads" {
  render "$PROJECT_ROOT/deploy/bases/infrastructure" || return

  local threads='.spec.galera.replicaThreads'
  local standard
  standard="$(standard_applier_threads)"
  assert_eq "spec.galera.replicaThreads is 4" "4" "$(val MariaDB openstack-db "$threads")"
  assert_eq "spec.galera.replicaThreads is an integer" '!!int' \
    "$(val MariaDB openstack-db "$threads | tag")"
  # An empty $standard (the Go line moved or was reworded) fails here too,
  # because the rendered value is never empty once check 1 passes.
  assert_eq "spec.galera.replicaThreads equals StandardDatabaseApplierThreads (${standard:-missing})" \
    "${standard:-missing}" "$(val MariaDB openstack-db "$threads")"
}

# --- Check 4: the kind overlay runs no Galera ---
@test "the kind overlay's MariaDB openstack/openstack-db spec.galera" {
  render "$PROJECT_ROOT/deploy/overlays/kind/infrastructure" || return

  assert_eq "deploy/overlays/kind/infrastructure renders spec.galera as {\"enabled\":false}" \
    '{"enabled":false}' "$(val MariaDB openstack-db '.spec.galera | to_json(0)')"
}
