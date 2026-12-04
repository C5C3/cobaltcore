#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the optional block-storage path in docs/quick-start-controlplane.md:
#   - the `### Create a first volume` check exists in Step 7
#   - the Step 6 condition table runs NeutronReady -> CinderReady -> NovaReady
#   - Step 4 carries the `::: details` container for the optional block
#   - Step 2 documents the WITH_NFS=true bring-up
#   - the `# block-storage.yaml` fragment names the two kind NFS exports and
#     the gateway hostname the guides under docs/guides/cinder/ rely on
#
# The YAML assertions run through `yq`, so they stay structural. Without `yq`
# on PATH they skip and the textual assertions still run.
#
# Usage: bin/bats tests/unit/docs/quick_start_controlplane_cinder.bats

load '../../lib/bats/common'
# shellcheck source=tests/lib/quick_start_controlplane.sh
source "$PROJECT_ROOT/tests/lib/quick_start_controlplane.sh"

QUICK_START_DOC="${QUICK_START_DOC:-$PROJECT_ROOT/docs/quick-start-controlplane.md}"

setup_file() {
  [[ -f "$QUICK_START_DOC" ]] || fail "$QUICK_START_DOC does not exist"
}

# --- Test 1: the Step 7 walkthrough heading ---
@test "Step 7 carries the '### Create a first volume' check" {
  assert_file_matches "'### Create a first volume' heading present" \
    "$QUICK_START_DOC" \
    '^### Create a first volume$'
}

# --- Test 2: the Step 6 condition table ---
@test "the table runs NeutronReady -> CinderReady -> NovaReady" {
  local chain
  chain="$(step6_chain "$QUICK_START_DOC")"
  if [[ -z "$chain" ]]; then
    fail "no condition table in Step 6 of $QUICK_START_DOC"
  fi
  assert_contains "CinderReady sits between NeutronReady and NovaReady" \
    "$chain" \
    'NeutronReady → CinderReady → NovaReady'
}

# --- Test 3: the Step 4 details container ---
@test "Step 4 opens the optional block-storage container" {
  assert_file_matches "'::: details Optional: block storage' container present" \
    "$QUICK_START_DOC" \
    '^::: details Optional: block storage (needs WITH_NFS=true in Step 2)$'
}

# --- Test 4: the Step 2 opt-in bring-up ---
@test "Step 2 documents the WITH_NFS bring-up" {
  assert_file_matches "WITH_NFS=true make deploy-infra is documented" \
    "$QUICK_START_DOC" \
    'WITH_NFS=true make deploy-infra'
}

# Extract the first fenced yaml block that begins with the `# block-storage.yaml`
# filename marker (the optional Step 4 fragment) into BLOCK_STORAGE_YAML.
extract_block_storage_yaml() {
  BLOCK_STORAGE_YAML="$BATS_TEST_TMPDIR/block-storage.yaml"

  awk '
  BEGIN { in_block = 0; found = 0 }
  /^```yaml[[:space:]]*$/ {
    # Peek the next line; only enter the block if it is "# block-storage.yaml".
    if ((getline next_line) > 0) {
      if (next_line ~ /^# block-storage\.yaml[[:space:]]*$/) {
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
' "$QUICK_START_DOC" > "$BLOCK_STORAGE_YAML" ||
    fail "could not locate the block-storage yaml block (looking for the \`# block-storage.yaml\` marker)"

  [[ -s "$BLOCK_STORAGE_YAML" ]] || fail "extracted block-storage yaml block is empty"
}

# --- Tests 5-8: the fragment's backend, backup and gateway values ---
assert_yaml_value() {
  local description="$1" expression="$2" expected="$3"
  echo "Test: $expression == $expected"
  extract_block_storage_yaml
  require_tool yq
  local actual
  actual="$(yq -r "$expression" "$BLOCK_STORAGE_YAML" 2>/dev/null)" || true
  assert_eq "$description" "$expected" "$actual"
}

bats_test_function --description "the volume backend's NFS server" -- assert_yaml_value "the volume backend's NFS server" \
  '.cinder.backends[0].nfs.server' 'nfs-server.openstack.svc.cluster.local'
bats_test_function --description "the volume backend's export path" -- assert_yaml_value "the volume backend's export path" \
  '.cinder.backends[0].nfs.path' '/volumes'
bats_test_function --description "the backup backend's export path" -- assert_yaml_value "the backup backend's export path" \
  '.cinder.backupBackend.nfs.path' '/backups'
bats_test_function --description "the Cinder gateway hostname" -- assert_yaml_value "the Cinder gateway hostname" \
  '.cinder.gateway.hostname' 'cinder.127-0-0-1.nip.io'
