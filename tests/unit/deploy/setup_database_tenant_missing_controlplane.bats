#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh fails loudly when the
# ControlPlane CR cannot be read, instead of silently falling back to the
# projection defaults (openstack-db / keystone).
#
# get_controlplane_field defaults on an empty kubectl result, which is correct
# for a genuinely-unset field but must NOT mask a missing CR or an unreachable
# cluster: without an up-front existence check the script would provision a
# database-engine tenant against the defaults for a ControlPlane that does not
# exist. This test drives the script with a kubectl stub that fails every lookup
# and asserts the ControlPlane-specific error surfaces.
#
# Usage: bin/bats tests/unit/deploy/setup_database_tenant_missing_controlplane.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT_UNDER_TEST="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/setup-database-tenant.sh"

# make_failing_kubectl
# Declares a kubectl fake that fails every invocation, simulating a missing
# ControlPlane CR (or an unreachable cluster).
make_failing_kubectl() {
  # Every lookup fails: the ControlPlane CR (and everything else) is unreachable.
  stub_on kubectl '*' --rc 1
}

# run_script <namespace> <controlplane>
# Runs the script with the kubectl fake in front of PATH (so date/base64/bash
# stay available).
# NAMESPACE is exported to a chainsaw-style ephemeral test namespace on purpose:
# chainsaw injects NAMESPACE=<test namespace> into every e2e script step, and
# common.sh must resolve the OpenBao namespace from OPENBAO_NAMESPACE (or its
# shared-services default) instead of picking that injected value up.
run_script() {
  local ns="$1" cp="$2"
  with_stubs env BAO_TOKEN="dummy-token" NAMESPACE="chainsaw-fresh-piranha" \
    bash "$SCRIPT_UNDER_TEST" "$ns" "$cp"
}

# ---------------------------------------------------------------------------
# Test: missing ControlPlane fails loudly instead of provisioning defaults
# ---------------------------------------------------------------------------
@test "setup-database-tenant.sh errors on a missing ControlPlane" {
  make_failing_kubectl

  run run_script "tenant-a" "cp-a"

  assert_nonzero_exit "script exits non-zero when the ControlPlane is unreadable" "$status"
  assert_contains "error names the missing ControlPlane, not a defaulted MariaDB" \
    "$output" "ControlPlane 'cp-a' not found in namespace 'tenant-a'"
  assert_not_contains "script does not provision a tenant against the defaults" \
    "$output" "Connection config written."
}

# ---------------------------------------------------------------------------
# Test: chainsaw-injected NAMESPACE does not redirect the OpenBao namespace
# ---------------------------------------------------------------------------
# Regression test for the e2e-controlplane failure where the chainsaw-injected
# NAMESPACE=<test namespace> leaked into common.sh and bao_exec tried
# `kubectl exec -n <test namespace> openbao-0` (pod not found). The OpenBao
# namespace must resolve from OPENBAO_NAMESPACE / its default, never from the
# generic NAMESPACE env var run_script poisons above.
@test "setup-database-tenant.sh ignores a chainsaw-injected NAMESPACE" {
  make_failing_kubectl

  run run_script "tenant-a" "cp-a"

  assert_contains "OpenBao namespace stays on the shared-services default" \
    "$output" "Namespace : shared-services"
  assert_not_contains "the injected test namespace never becomes the exec target" \
    "$output" "Namespace : chainsaw-fresh-piranha"
}
