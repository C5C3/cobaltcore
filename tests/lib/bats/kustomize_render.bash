# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# Shared kustomize render helpers for the tests that pin an overlay's rendered
# objects, loaded after common.bash:
#
#   load '../../lib/bats/kustomize_render'
#
# Loaded by cert_manager_release, gateway_certificates,
# mariadb_applier_threads, mariadb_max_connections, maxscale_single_writer,
# maxscale_tls_issuer, metal_stack_ceph, metal_stack_chaos_mesh,
# metal_stack_controlplane, metal_stack_dizzy_soak, metal_stack_dizzy,
# metal_stack_hypervisor, metal_stack_nfs, metal_stack_overlay and
# metal_stack_prometheus under tests/unit/deploy/. render writes
# RENDERED, which val and count_named read.
#
# How a render that cannot be read is reported (a skip without kustomize or
# yq, a failure on a failing or empty build) is one rule. Kept here so a
# change to it is edited once instead of once per test.
#
# Runs under Bash 3.2, like every native test file.

have() {
  command -v "$1" >/dev/null 2>&1
}

# render <dir>
# Renders <dir> into RENDERED. Skips the test when kustomize or yq is missing.
# When the render cannot be read, records a soft failure (the build failed,
# or it produced no document) and returns 1.
# The test then fails also where the caller goes on with || continue or an if.
render() {
  local dir="$1"

  require_tool kustomize yq

  # No --load-restrictor: kubectl apply -k cannot pass one either.
  if ! RENDERED="$(kustomize build "$dir" 2>&1)"; then
    head -20 <<<"$RENDERED"
    soft fail "kustomize build $dir failed (default LoadRestrictionsRootOnly)"
    return 1
  fi

  local count
  count="$(printf '%s\n' "$RENDERED" | yq -N -r 'select(. != null) | .kind' - | grep -c .)" || true
  if [[ "$count" -eq 0 ]]; then
    soft fail "kustomize build $dir rendered no document"
    return 1
  fi
}

# val <kind> <name> <expression>
# The value <expression> yields on the rendered object of <kind> named <name>.
val() {
  printf '%s\n' "$RENDERED" |
    yq -N -r "select(.kind == \"$1\" and .metadata.name == \"$2\") | $3" - | sed -n 1p
}

# count_named <kind> <name>
# How many rendered objects of <kind> are named <name>.
count_named() {
  printf '%s\n' "$RENDERED" |
    yq -N -r "select(.kind == \"$1\" and .metadata.name == \"$2\") | .metadata.name" - | grep -c .
}

# resource_entries <kustomization>
# The items of the top-level resources key; the range ends at the next
# top-level key.
resource_entries() {
  awk '
    /^resources:/ { in_list = 1; next }
    in_list && /^[^[:space:]#-]/ { in_list = 0 }
    in_list && /^[[:space:]]*-[[:space:]]+/ {
      sub(/^[[:space:]]*-[[:space:]]+/, ""); sub(/[[:space:]]+$/, ""); print
    }
  ' "$1"
}
