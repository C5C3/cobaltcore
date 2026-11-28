#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/kind-config.yaml exposes the host :443 → container :31443 port
# mapping that bridges `https://keystone.127-0-0-1.nip.io/v3` to the Envoy
# Gateway NodePort data plane.
#
# Uses `yq` to assert the presence and shape of the port mapping so that
# formatting changes (indentation, key order) do not break the test. Skipped
# when `yq` is not installed.
#
# Usage: bin/bats tests/unit/hack/kind_config_port_mapping.bats

load '../../lib/bats/common'

KIND_CONFIG_FILE="$PROJECT_ROOT/hack/kind-config.yaml"

# --- Test 2: nodes[0] has the hostPort:443 extraPortMapping with the
#             expected shape ---
@test "nodes[0].extraPortMappings[hostPort==443] is containerPort=31443 TCP" {
  require_tool yq

  # Select the port mapping under nodes[0] whose hostPort is 443 and assert
  # the three fields that the kind bridge depends on plus the listenAddress
  # which keeps the endpoint local-only.
  local mapping
  mapping="$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 443)' "$KIND_CONFIG_FILE")"

  if [[ -z "$mapping" ]]; then
    fail "no extraPortMappings entry with hostPort=443 under nodes[0]"
  fi

  assert_eq "nodes[0].extraPortMappings[hostPort=443].containerPort is 31443" \
    "31443" \
    "$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 443) | .containerPort' "$KIND_CONFIG_FILE")"

  assert_eq "nodes[0].extraPortMappings[hostPort=443].protocol is TCP" \
    "TCP" \
    "$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 443) | .protocol' "$KIND_CONFIG_FILE")"

  assert_eq "nodes[0].extraPortMappings[hostPort=443].listenAddress is 127.0.0.1" \
    "127.0.0.1" \
    "$(yq -r '.nodes[0].extraPortMappings[] | select(.hostPort == 443) | .listenAddress' "$KIND_CONFIG_FILE")"

  # There must be exactly one mapping for hostPort=443 — duplicates would
  # make kind fail to create the cluster.
  local count
  count="$(yq -r '[.nodes[0].extraPortMappings[] | select(.hostPort == 443)] | length' "$KIND_CONFIG_FILE")"
  assert_eq "exactly one hostPort=443 entry" "1" "$count"

  # Sanity check: the node this mapping lives under must be the control-plane.
  local role
  role="$(yq -r '.nodes[0].role' "$KIND_CONFIG_FILE")"
  assert_eq "nodes[0].role is control-plane" "control-plane" "$role"
}
