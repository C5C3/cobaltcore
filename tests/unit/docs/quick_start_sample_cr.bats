#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the Step 7 sample Keystone CR in docs/quick-start.md carries the
# `spec.gateway` block introduced by (/):
#   - spec.gateway.parentRef.name == "openstack-gw"
#   - spec.gateway.hostname       == "keystone.127-0-0-1.nip.io"
#   - spec.gateway.path           == "/"
#
# The test extracts the first ```yaml block immediately following the
# `# keystone.yaml` filename marker and pipes it through `yq` so the
# assertion remains structural (not a brittle regex).
#
# Usage: bin/bats tests/unit/docs/quick_start_sample_cr.bats

load '../../lib/bats/common'

QUICK_START="$PROJECT_ROOT/docs/quick-start.md"

setup_file() {
  [[ -f "$QUICK_START" ]] || fail "$QUICK_START does not exist"

  # Extract the first fenced yaml block that begins with the `# keystone.yaml`
  # filename marker (the Step 7 sample CR). The awk program keeps the
  # indentation it had at file level, so that git still follows this file as a
  # rename (below 50 percent similarity otherwise).
  SAMPLE_YAML="$BATS_FILE_TMPDIR/sample.yaml"
  export SAMPLE_YAML

  awk '
  BEGIN { in_block = 0; found = 0 }
  /^```yaml[[:space:]]*$/ {
    # Peek the next line; only enter the block if it is "# keystone.yaml".
    if ((getline next_line) > 0) {
      if (next_line ~ /^# keystone\.yaml[[:space:]]*$/) {
        in_block = 1
        found = 1
        next
      } else {
        # not our block — discard and continue
        next
      }
    }
    next
  }
  in_block && /^```[[:space:]]*$/ { in_block = 0; exit }
  in_block { print }
  END { if (!found) exit 1 }
  ' "$QUICK_START" > "$SAMPLE_YAML" ||
    fail "could not locate the Step 7 sample CR yaml block (looking for the \`# keystone.yaml\` marker)"

  [[ -s "$SAMPLE_YAML" ]] || fail "extracted sample CR yaml block is empty"
}

setup() {
  require_tool yq
}

# --- Test 1: parentRef.name ---
test_parent_ref_name() {
  echo "Test: spec.gateway.parentRef.name == openstack-gw"
  local actual
  actual="$(yq -r '.spec.gateway.parentRef.name' "$SAMPLE_YAML" 2>/dev/null)" || true
  assert_eq "spec.gateway.parentRef.name value" "openstack-gw" "$actual"
}

# --- Test 2: hostname ---
test_hostname() {
  echo "Test: spec.gateway.hostname == keystone.127-0-0-1.nip.io"
  local actual
  actual="$(yq -r '.spec.gateway.hostname' "$SAMPLE_YAML" 2>/dev/null)" || true
  assert_eq "spec.gateway.hostname value" "keystone.127-0-0-1.nip.io" "$actual"
}

# --- Test 3: path ---
test_path() {
  echo "Test: spec.gateway.path == /"
  local actual
  actual="$(yq -r '.spec.gateway.path' "$SAMPLE_YAML" 2>/dev/null)" || true
  assert_eq "spec.gateway.path value" "/" "$actual"
}

# The functions stay, with the echo of their name, and are registered one by
# one: as @test blocks, git would no longer see this file as a rename of its
# old script (below 50 percent similarity).
bats_test_function --description "spec.gateway.parentRef.name == openstack-gw" -- test_parent_ref_name
bats_test_function --description "spec.gateway.hostname == keystone.127-0-0-1.nip.io" -- test_hostname
bats_test_function --description "spec.gateway.path == /" -- test_path
