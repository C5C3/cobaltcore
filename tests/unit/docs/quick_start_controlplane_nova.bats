#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the compute service in docs/quick-start-controlplane.md:
#   - Step 7 carries the `### Boot a first server` check
#   - the condition table of Step 6 runs CinderReady -> NovaReady ->
#     ServiceAccountsReady, the aggregate's count matches the operator's
#     subConditionTypes, and the table names every entry of it once
#   - the optional server boot applies the deploy/overlays/kind/fake-compute overlay and
#     boots with --nic none, since the devstack runs no OVN chassis
#   - the `# controlplane.yaml` CR of Step 4 publishes the compute API on
#     nova.127-0-0-1.nip.io with the :8443 public endpoint, carries none of the
#     optional nova blocks, and the hostname is a listener of the kind Gateway
#
# The YAML assertions run through `yq`, so they stay structural. Without `yq`
# on PATH they skip and the textual assertions still run.
#
# Usage: bin/bats tests/unit/docs/quick_start_controlplane_nova.bats
#   QUICK_START_DOC=<path> overrides the page under test.

load '../../lib/bats/common'
# shellcheck source=tests/lib/quick_start_controlplane.sh
source "$PROJECT_ROOT/tests/lib/quick_start_controlplane.sh"

QUICK_START_DOC="${QUICK_START_DOC:-$PROJECT_ROOT/docs/quick-start-controlplane.md}"
# shellcheck disable=SC2034 # a row names it, assert_yaml_value reads it as ${!file}
GATEWAY_MANIFEST="$PROJECT_ROOT/deploy/overlays/kind/base/openstack-gateway.yaml"
CONTROLPLANE_CONTROLLER="$PROJECT_ROOT/operators/c5c3/internal/controller/controlplane_controller.go"
NOVA_HOSTNAME="nova.127-0-0-1.nip.io"

setup_file() {
  [[ -f "$QUICK_START_DOC" ]] || fail "$QUICK_START_DOC does not exist"
}

# --- Test 1: the Step 7 walkthrough heading ---
@test "Step 7 carries the '### Boot a first server' check" {
  assert_file_matches "'### Boot a first server' heading present" \
    "$QUICK_START_DOC" \
    '^### Boot a first server$'
}

# --- Test 2: the Step 6 condition table ---
@test "the table runs CinderReady -> NovaReady -> ServiceAccountsReady" {
  local want chain want_names have_names
  chain="$(step6_chain "$QUICK_START_DOC")"
  if [[ -z "$chain" ]]; then
    fail "no condition table in Step 6 of $QUICK_START_DOC"
  fi
  assert_contains "NovaReady sits between CinderReady and ServiceAccountsReady" \
    "$chain" \
    'CinderReady → NovaReady → ServiceAccountsReady'

  # The count comes from the operator's subConditionTypes, the list the
  # aggregate Ready is computed over, so a service that adds a condition fails
  # here until the prose and the table name it.
  want="$(awk '/^var subConditionTypes = \[\]string\{/{f=1;next} f&&/^\}/{exit} f&&/conditionType/{n++} END{print n+0}' \
    "$CONTROLPLANE_CONTROLLER" 2>/dev/null)" || true
  if [[ -z "$want" || "$want" -eq 0 ]]; then
    fail "could not count subConditionTypes in $CONTROLPLANE_CONTROLLER"
  fi
  assert_file_contains_fixed "the aggregate counts all $want sub-conditions" \
    "$QUICK_START_DOC" \
    "all $want sub-conditions"

  # The names come from the same slice, each constant resolved to its string
  # in a first pass over the file, so a row that repeats one condition in
  # place of another fails here too.
  want_names="$(awk '
    NR == FNR { if ($2 == "=" && $3 ~ /^"/) { v = $3; gsub(/"/, "", v); value[$1] = v }; next }
    /^var subConditionTypes = \[\]string\{/ { in_slice = 1; next }
    in_slice && /^\}/ { exit }
    in_slice { gsub(/[\t ,"]/, ""); print ($0 in value ? value[$0] : $0) }
  ' "$CONTROLPLANE_CONTROLLER" "$CONTROLPLANE_CONTROLLER" | LC_ALL=C sort)"
  have_names="$(awk -F ' → ' '{ for (i = 1; i <= NF; i++) print $i }' <<<"$chain" | LC_ALL=C sort)"
  assert_eq "the Step 6 table names every sub-condition once" \
    "$want_names" "$have_names"
}

# --- Test 3: the optional server boot ---
@test "the optional server boot applies the fake compute and boots without a network" {
  assert_file_contains_fixed "the fake-compute overlay is applied with kubectl apply -k" \
    "$QUICK_START_DOC" \
    'kubectl apply -k deploy/overlays/kind/fake-compute'
  assert_file_contains_fixed "the server boots with --nic none" \
    "$QUICK_START_DOC" \
    '--nic none'
}

# Extract the first fenced yaml block that begins with the `# controlplane.yaml`
# filename marker into CONTROLPLANE_YAML: the Step 4 CR the reader applies (the
# fully expanded form further down carries the same marker and comes second).
extract_controlplane_yaml() {
  CONTROLPLANE_YAML="$BATS_TEST_TMPDIR/controlplane.yaml"

  awk '
  BEGIN { in_block = 0; found = 0 }
  /^```yaml[[:space:]]*$/ {
    # Peek the next line; only enter the block if it is "# controlplane.yaml".
    if ((getline next_line) > 0) {
      if (next_line ~ /^# controlplane\.yaml[[:space:]]*$/) {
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
' "$QUICK_START_DOC" > "$CONTROLPLANE_YAML" ||
    fail "could not locate the ControlPlane yaml block (looking for the \`# controlplane.yaml\` marker)"

  [[ -s "$CONTROLPLANE_YAML" ]] || fail "extracted ControlPlane yaml block is empty"
}

# --- Tests 4-7: the nova block and the Gateway listener it needs ---
# A row passes the name of the variable that holds its file, read here as
# ${!file}: bats expands the arguments of a registration when it gathers the
# tests, before the extraction has set CONTROLPLANE_YAML.
assert_yaml_value() {
  local description="$1" file="$2" expression="$3" expected="$4"
  echo "Test: $expression == $expected"
  extract_controlplane_yaml
  require_tool yq
  local actual
  actual="$(yq -N -r "$expression" "${!file}" 2>/dev/null)" || true
  assert_eq "$description" "$expected" "$actual"
}

bats_test_function --description "the Nova gateway hostname" -- assert_yaml_value "the Nova gateway hostname" CONTROLPLANE_YAML \
  '.spec.services.nova.gateway.hostname' "$NOVA_HOSTNAME"
bats_test_function --description "the Nova public endpoint carries the :8443 host port" -- assert_yaml_value "the Nova public endpoint carries the :8443 host port" CONTROLPLANE_YAML \
  '.spec.services.nova.publicEndpoint' "https://$NOVA_HOSTNAME:8443"
bats_test_function --description "the nova block sets none of the optional console, metadata or credential blocks" -- assert_yaml_value "the nova block sets none of the optional console, metadata or credential blocks" \
  CONTROLPLANE_YAML \
  '.spec.services.nova | has("consoleProxy") or has("metadataGateway") or has("databaseCredentialsMode")' \
  'false'
bats_test_function --description "the kind Gateway carries a listener for the Nova hostname" -- assert_yaml_value "the kind Gateway carries a listener for the Nova hostname" GATEWAY_MANIFEST \
  "select(.kind == \"Gateway\") | .spec.listeners[] | select(.hostname == \"$NOVA_HOSTNAME\") | .name" \
  'https-nova'
