#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the node-level groundwork contract stays documented across the four
# pages that carry it:
#   - docs/reference/ci-cd/ci-workflow.md has the
#     `### Kernel-module-dependent suites` subsection and states the gating
#     rule with WITH_OVN_KERNEL_MODULES, hack/kind-config-multinode.yaml and
#     `continue-on-error: true`.
#   - docs/contributing/adding-a-new-operator.md has the
#     `## Node-level workloads` section and names the two non-Restricted
#     security-context helpers plus the access value a node-level workload
#     depends on, and why per-node state is persisted in a namespaced object
#     rather than a Node annotation.
#   - docs/reference/target-clusters.md documents what the chassis layer added
#     (daemonsets, gated with the privilegedNamespaces PodSecurity label), what
#     that label costs, and how to take it off again.
#   - docs/reference/infrastructure/e2e-deployment.md keeps KIND_CONFIG and
#     WITH_OVN_KERNEL_MODULES as rows of its environment-variable table, not
#     as passing prose mentions.
#
# Usage: bin/bats tests/unit/docs/node_level_groundwork_docs.bats

load '../../lib/bats/common'

CI_DOC="$PROJECT_ROOT/docs/reference/ci-cd/ci-workflow.md"
OPERATOR_DOC="$PROJECT_ROOT/docs/contributing/adding-a-new-operator.md"
TARGET_DOC="$PROJECT_ROOT/docs/reference/target-clusters.md"
E2E_DOC="$PROJECT_ROOT/docs/reference/infrastructure/e2e-deployment.md"

setup_file() {
  local doc
  for doc in "$CI_DOC" "$OPERATOR_DOC" "$TARGET_DOC" "$E2E_DOC"; do
    [[ -f "$doc" ]] || fail "$doc does not exist"
  done
}

# --- Test 1: ci-workflow.md carries the gating rule ---
@test "ci-workflow.md documents the kernel-module gating rule" {
  assert_file_matches "'### Kernel-module-dependent suites' heading present" \
    "$CI_DOC" \
    '^### Kernel-module-dependent suites'
  assert_file_matches "gating rule names WITH_OVN_KERNEL_MODULES" \
    "$CI_DOC" \
    'WITH_OVN_KERNEL_MODULES'
  assert_file_matches "gating rule names hack/kind-config-multinode.yaml" \
    "$CI_DOC" \
    'hack/kind-config-multinode\.yaml'
  assert_file_matches "gating rule names the non-blocking entry state" \
    "$CI_DOC" \
    'continue-on-error: true'
}

# --- Test 2: adding-a-new-operator.md carries the per-node pattern ---
@test "adding-a-new-operator.md documents the node-level workload pattern" {
  assert_file_matches "'## Node-level workloads' section present" \
    "$OPERATOR_DOC" \
    '^## Node-level workloads'
  assert_file_matches "posture rule names CapabilitySecurityContext" \
    "$OPERATOR_DOC" \
    'CapabilitySecurityContext'
  assert_file_matches "posture rule names PrivilegedSecurityContext" \
    "$OPERATOR_DOC" \
    'PrivilegedSecurityContext'
  # Both helpers ship in internal/common/deployment, beside
  # RestrictedSecurityContext. A reader who greps for the two names above has to
  # learn from the page which one a container takes, and where they came from.
  assert_file_matches "the two escapes are placed in the shared package" \
    "$OPERATOR_DOC" \
    'two escapes beside it'
  assert_file_matches "the escapes are dated to the chassis that added them" \
    "$OPERATOR_DOC" \
    'added with the OVN chassis'
  # The system-id is persisted in the namespaced per-node object, not in a Node
  # annotation: patch on nodes cannot be narrowed to one annotation key, so the
  # access chart grants nodes read-only. Pin the rejection so a revision that
  # reintroduces the Node annotation has to revisit the grant too.
  assert_file_matches "per-node values route the system-id to the namespaced object" \
    "$OPERATOR_DOC" \
    'stores it in the same namespaced per-node object'
  assert_file_matches "per-node values reject the Node-annotation alternative" \
    "$OPERATOR_DOC" \
    'grants `nodes` read-only and has no `patch` opt-in at all'
  assert_file_matches "posture rule cites the privilegedNamespaces value" \
    "$OPERATOR_DOC" \
    'privilegedNamespaces'
}

# --- Test 3: target-clusters.md documents the chassis grants ---
@test "target-clusters.md documents the grants a node-level workload needs" {
  assert_file_matches "per-namespace Role grant on daemonsets documented" \
    "$TARGET_DOC" \
    'daemonsets'
  assert_file_matches "privilegedNamespaces value documented" \
    "$TARGET_DOC" \
    'privilegedNamespaces'
  # What the label costs, and how to take it off again. Both are the parts an
  # operator opting in has to read before it does, and neither is enforceable
  # by the chart.
  assert_file_matches "the node-root reach of the label is stated" \
    "$TARGET_DOC" \
    'root on every schedulable node'
  assert_file_matches "the manual label removal is named" \
    "$TARGET_DOC" \
    'kubectl label namespace <ns> pod-security.kubernetes.io/enforce-'
  # createNamespaces: false is the third revocation that strands the label: the
  # chart stops rendering the Namespace while helm.sh/resource-policy: keep
  # holds the live one, so the privileged label outlives the value that asked
  # for it while the Role still grants create on workloads there. It is also the
  # mode the multi-cluster CI job installs in, so a page that enumerates only
  # uninstall and namespaces would read as the safe posture.
  assert_file_matches "the three stranding revocations are enumerated" \
    "$TARGET_DOC" \
    'The other three revocations do not'
  # The three are not equal in what they leave behind. templates/role.yaml
  # ranges over values.namespaces and carries no resource-policy annotation, so
  # only createNamespaces: false strands the label next to a Role that still
  # grants create on workloads; the other two take the Role with them. A page
  # that reads the Role as surviving all three overstates two of them.
  assert_file_matches "the stranded Role is scoped to the one revocation that keeps it" \
    "$TARGET_DOC" \
    'take the Role with them and leave only the label'
  assert_file_matches "an empty privilegedNamespaces is not read as enforcement" \
    "$TARGET_DOC" \
    'empty `privilegedNamespaces` proves nothing while'
  # No writable half on nodes anywhere in the chart.
  assert_file_not_matches "no nodePatch value is documented" \
    "$TARGET_DOC" \
    'nodePatch'
}

# --- Test 4: e2e-deployment.md keeps both knobs as table rows ---
@test "e2e-deployment.md lists KIND_CONFIG and WITH_OVN_KERNEL_MODULES as table rows" {
  # Anchor on the leading backticked name in the first column so a prose
  # mention outside the environment-variable table does not satisfy the check.
  assert_file_matches "KIND_CONFIG has an environment-variable table row" \
    "$E2E_DOC" \
    '^| `KIND_CONFIG` |'
  assert_file_matches "WITH_OVN_KERNEL_MODULES has an environment-variable table row" \
    "$E2E_DOC" \
    '^| `WITH_OVN_KERNEL_MODULES` |'
}
