#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify docs/quick-start-extended.md's "Access Keystone from your local
# machine" section keeps the nip.io Gateway endpoint as the primary flow
# and `kubectl port-forward svc/keystone` confined to the Fallback
# subsection. Sub-resource Service name is bare `keystone` (no `-api`
# suffix).
#
# Assertions:
#   1. `## Access Keystone from your local machine` exists
#   2. Between that heading and the `### Fallback: kubectl port-forward`
#      subheading, there is NO `kubectl port-forward svc/keystone`
#      command (the primary flow must not rely on port-forward).
#   3. A nip.io explainer paragraph sits inside the primary section
#      (searches for `nip.io` between the two headings).
#   4. An `### Accept the self-signed certificate` subsection exists.
#   5. The `### Fallback: kubectl port-forward` subsection exists and
#      contains the port-forward command.
#
# Usage: bin/bats tests/unit/docs/quick_start_access_section.bats

load '../../lib/bats/common'

QUICK_START="$PROJECT_ROOT/docs/quick-start-extended.md"

# --- Locate the line numbers of the three anchor headings ---
setup_file() {
  [[ -f "$QUICK_START" ]] || fail "$QUICK_START does not exist"

  access_line="$( { grep -n '^## Access Keystone from your local machine$' "$QUICK_START" || true; } | sed -n 1p | cut -d: -f1)"
  export access_line
  fallback_line="$( { grep -n '^### Fallback: ' "$QUICK_START" || true; } | sed -n 1p | cut -d: -f1)"
  export fallback_line
  accept_line="$( { grep -n '^### Accept the self-signed certificate$' "$QUICK_START" || true; } | sed -n 1p | cut -d: -f1)"
  export accept_line
}

setup() {
  set -o pipefail
}

# --- Test 1: primary section heading exists ---
test_primary_section_heading() {
  echo "Test: '## Access Keystone from your local machine' heading exists"
  if [[ -n "$access_line" ]]; then
    check_passed "found at line $access_line"
  else
    fail "'## Access Keystone from your local machine' heading not found"
  fi
}

# --- Test 2: no `kubectl port-forward svc/keystone` before Fallback ---
test_no_portforward_before_fallback() {
  echo "Test: no 'kubectl port-forward svc/keystone' appears in the primary section"

  if [[ -z "$access_line" || -z "$fallback_line" ]]; then
    echo "    access heading line: '${access_line:-<none>}' fallback heading line: '${fallback_line:-<none>}'"
    fail "missing anchor heading(s); cannot perform range check"
  fi

  if (( access_line >= fallback_line )); then
    fail "Fallback heading (line $fallback_line) must appear AFTER the primary heading (line $access_line)"
  fi

  local window
  window="$(sed -n "${access_line},$((fallback_line - 1))p" "$QUICK_START")"

  if grep -q 'kubectl port-forward svc/keystone' <<<"$window"; then
    fail "'kubectl port-forward svc/keystone' found in the primary section (should be in Fallback only)"
  else
    check_passed "primary section does not use 'kubectl port-forward svc/keystone'"
  fi
}

# --- Test 3: nip.io explainer sits inside the primary section ---
test_nip_io_explainer_present() {
  echo "Test: nip.io explainer paragraph appears inside the primary section"

  if [[ -z "$access_line" || -z "$fallback_line" ]]; then
    fail "missing anchor heading(s); cannot perform range check"
  fi

  local window
  window="$(sed -n "${access_line},$((fallback_line - 1))p" "$QUICK_START")"

  if grep -q 'nip.io' <<<"$window"; then
    check_passed "primary section mentions nip.io"
  else
    fail "primary section does not mention nip.io"
  fi
}

# --- Test 4: `### Accept the self-signed certificate` subsection exists ---
test_accept_self_signed_subsection() {
  echo "Test: '### Accept the self-signed certificate' subsection exists"
  if [[ -n "$accept_line" ]]; then
    check_passed "found at line $accept_line"
  else
    fail "'### Accept the self-signed certificate' heading not found"
  fi
}

# --- Test 5: Fallback subsection exists and contains the port-forward command ---
test_fallback_contains_portforward() {
  echo "Test: Fallback subsection contains kubectl port-forward svc/keystone"

  if [[ -z "$fallback_line" ]]; then
    fail "Fallback heading not found"
  fi

  local fallback_tail
  fallback_tail="$(tail -n +"$fallback_line" "$QUICK_START")"

  if grep -q 'kubectl port-forward svc/keystone' <<<"$fallback_tail"; then
    check_passed "Fallback section contains the port-forward command"
  else
    fail "Fallback section does not contain 'kubectl port-forward svc/keystone'"
  fi
}

# The functions stay, with the echo of their name, and are registered one by
# one: as @test blocks, git would no longer see this file as a rename of its
# old script (below 50 percent similarity).
bats_test_function --description "'## Access Keystone from your local machine' heading exists" -- test_primary_section_heading
bats_test_function --description "no 'kubectl port-forward svc/keystone' appears in the primary section" -- test_no_portforward_before_fallback
bats_test_function --description "nip.io explainer paragraph appears inside the primary section" -- test_nip_io_explainer_present
bats_test_function --description "'### Accept the self-signed certificate' subsection exists" -- test_accept_self_signed_subsection
bats_test_function --description "Fallback subsection contains kubectl port-forward svc/keystone" -- test_fallback_contains_portforward
