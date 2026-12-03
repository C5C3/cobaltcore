#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify deploy/bases/shared-openbao/bootstrap/setup-eso-tenant.sh fails loudly when the
# tenant namespace cannot be read, instead of applying the ServiceAccount /
# Certificate / SecretStore into a missing namespace (which would surface a less
# actionable error later). Mirrors setup_database_tenant_missing_controlplane.bats.
#
# Usage: bin/bats tests/unit/deploy/setup_eso_tenant_missing_namespace.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT_UNDER_TEST="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/setup-eso-tenant.sh"

# make_failing_kubectl
# Declares a kubectl fake that fails every invocation, simulating a missing
# namespace (or an unreachable cluster).
make_failing_kubectl() {
  # Every lookup fails: the namespace (and everything else) is unreachable.
  stub_on kubectl '*' --rc 1
}

# ---------------------------------------------------------------------------
# Test: missing namespace fails loudly instead of applying manifests
# ---------------------------------------------------------------------------
test_missing_namespace_fails_loudly() {
  make_failing_kubectl

  run with_stubs bash "$SCRIPT_UNDER_TEST" "tenant-a"

  assert_nonzero_exit "script exits non-zero when the namespace is unreadable" "$status"
  assert_contains "error names the missing namespace" \
    "$output" "namespace 'tenant-a' not found"
  assert_not_contains "script does not apply the SecretStore against a missing namespace" \
    "$output" "Applying SecretStore"
}

# ---------------------------------------------------------------------------
# Test: usage error when no namespace argument is given
# ---------------------------------------------------------------------------
test_missing_argument_fails() {
  run bash "$SCRIPT_UNDER_TEST"

  assert_nonzero_exit "script exits non-zero without a namespace argument" "$status"
  assert_contains "error shows the usage line" \
    "$output" "usage: setup-eso-tenant.sh <namespace>"
}

# ---------------------------------------------------------------------------
# Run
# ---------------------------------------------------------------------------
# Functions stay registered: as @test blocks git would lose this file's history.
bats_test_function --description "setup-eso-tenant.sh errors on a missing namespace" -- \
test_missing_namespace_fails_loudly
bats_test_function --description "setup-eso-tenant.sh errors when no namespace argument is given" -- \
test_missing_argument_fails
