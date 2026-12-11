#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the production MariaDB runs the server-wide connection limit of
# the Standard sizing profile, and that the kind overlay keeps it. No CI job
# deploys the production base, so this render is CI's only check of the
# value. kustomize build deploy/bases/infrastructure runs once, and the test
# checks:
#
#   1. MariaDB/openstack-db renders spec.myCnf with the line
#      max_connections=1000.
#   2. That value equals StandardDatabaseMaxConnections in
#      operators/c5c3/api/v1alpha1/sizing_profiles.go, so the base and the
#      Standard profile stay equal.
#
# kustomize build deploy/overlays/kind/infrastructure runs second, and the
# test checks:
#
#   3. MariaDB/openstack-db renders the same max_connections line: the kind
#      overlay patches the topology, not the my.cnf.
#
# render (tests/lib/bats/kustomize_render.bash) skips each test without
# kustomize or yq, and fails it when the build fails or renders nothing.
#
# Usage: bin/bats tests/unit/deploy/mariadb_max_connections.bats

load '../../lib/bats/common'
load '../../lib/bats/kustomize_render'

SIZING_PROFILES="$PROJECT_ROOT/operators/c5c3/api/v1alpha1/sizing_profiles.go"

RENDERED=""

# standard_max_connections prints <n> from the line
# `StandardDatabaseMaxConnections int32 = <n>` in sizing_profiles.go, or
# nothing when the line is missing.
standard_max_connections() {
  sed -nE 's/^[[:space:]]*(const[[:space:]]+)?StandardDatabaseMaxConnections int32 = ([0-9]+)$/\2/p' \
    "$SIZING_PROFILES" | head -n 1
}

# rendered_max_connections prints <n> from the max_connections=<n> line of the
# rendered spec.myCnf of MariaDB/openstack-db, or nothing when the line is
# missing. It reads the whole block: val keeps the first line of a value only.
rendered_max_connections() {
  printf '%s\n' "$RENDERED" |
    yq -N -r 'select(.kind == "MariaDB" and .metadata.name == "openstack-db") | .spec.myCnf' - |
    sed -nE 's/^[[:space:]]*max_connections[[:space:]]*=[[:space:]]*([0-9]+)[[:space:]]*$/\1/p' |
    head -n 1
}

# --- Checks 1 and 2: the connection limit of the production MariaDB ---
@test "MariaDB openstack/openstack-db spec.myCnf max_connections" {
  render "$PROJECT_ROOT/deploy/bases/infrastructure" || return

  local standard
  standard="$(standard_max_connections)"
  assert_eq "spec.myCnf sets max_connections=1000" "1000" "$(rendered_max_connections)"
  # An empty $standard (the Go line moved or was reworded) fails here too,
  # because the rendered value is never empty once check 1 passes.
  assert_eq "spec.myCnf max_connections equals StandardDatabaseMaxConnections (${standard:-missing})" \
    "${standard:-missing}" "$(rendered_max_connections)"
}

# --- Check 3: the kind overlay keeps the limit ---
@test "the kind overlay's MariaDB openstack/openstack-db spec.myCnf max_connections" {
  render "$PROJECT_ROOT/deploy/overlays/kind/infrastructure" || return

  assert_eq "deploy/overlays/kind/infrastructure renders max_connections=1000" \
    "1000" "$(rendered_max_connections)"
}
