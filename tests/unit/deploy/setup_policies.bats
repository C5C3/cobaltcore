#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify deploy/bases/shared-openbao/bootstrap/setup-policies.sh, which writes
# every HCL policy of a directory to OpenBao: the name and the body of each
# policy, the auth-mount accessor it fills in, the four ways it fails, and its
# defaults for the directory and the namespace.
#
# The script runs in place against a fake kubectl, with POLICIES_DIR on a
# directory of the test. The fake answers the two bao calls of the script: it
# prints the list of the auth mounts and saves the body of a policy it gets
# on stdin as $STUB_DIR/state/<policy>.hcl. The tests need jq, which the script
# reads the accessor with. Whether OpenBao accepts a policy is not covered.
#
# Usage: bin/bats tests/unit/deploy/setup_policies.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

BASE="$PROJECT_ROOT/deploy/bases/shared-openbao"
SCRIPT="$BASE/bootstrap/setup-policies.sh"
PLACEHOLDER="KUBERNETES_MANAGEMENT_ACCESSOR"
ACCESSOR="auth_kubernetes_0a1b2c3d"
# The start of a bao call in the pod, as bao_exec of common.sh builds it.
BAO="openbao-0 -- env BAO_ADDR=https://127.0.0.1:8200 BAO_TOKEN=root-token"
BAO="$BAO VAULT_CACERT=/openbao/tls/ca.crt VAULT_CLIENT_CERT=/openbao/client-tls/tls.crt"
BAO="$BAO VAULT_CLIENT_KEY=/openbao/client-tls/tls.key bao"
AUTH_LIST="exec -n shared-services $BAO auth list -format=json"
POLICY_WRITE="exec -i -n shared-services $BAO policy write"

setup() {
  require_tool jq
  # The variables the script and its common.sh read.
  unset OPENBAO_NAMESPACE BAO_ADDR VAULT_CACERT VAULT_CLIENT_CERT VAULT_CLIENT_KEY
  # Chainsaw sets NAMESPACE in every step, so no call may take it from there.
  export NAMESPACE=chainsaw-test
  export BAO_TOKEN=root-token POLICIES_DIR="$BATS_TEST_TMPDIR/policies"
  mkdir "$POLICIES_DIR"
  stub_on kubectl '* bao auth list -format=json' \
    --out '{"kubernetes/management/":{"accessor":"'"$ACCESSOR"'"},"token/":{"accessor":"auth_token_1"}}'
  # The name of the policy is the last argument but one, before the - for stdin.
  stub_on kubectl 'exec -i * bao policy write * -' \
    --exec 'shift "$(($# - 2))"; cat >"$STUB_DIR/state/$1.hcl"'
}

# policy <accessor>: print a policy that has the accessor, or the placeholder
# for it, twice on one line.
policy() {
  echo "path \"kv/data/{{identity.entity.aliases.$1.name}}/{{identity.entity.aliases.$1.id}}\" {}"
}

run_script() {
  run --separate-stderr with_stubs bash "$SCRIPT"
}

# log_lines: print stdout of the last run without the timestamps.
log_lines() {
  sed 's/^\[[0-9TZ:-]*\] //' <<<"$output"
}

@test "each policy goes over stdin under the basename of its file, without a look at the auth mounts" {
  printf 'path "kv/data/alpha" {}\n' >"$POLICIES_DIR/alpha.hcl"
  printf 'path "kv/data/beta" {}\n' >"$POLICIES_DIR/beta.hcl"
  printf 'resources: []\n' >"$POLICIES_DIR/kustomization.yaml"
  run_script
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it logs each policy and the total" "=== Applying OpenBao policies from $POLICIES_DIR ===
Writing policy 'alpha' from $POLICIES_DIR/alpha.hcl...
Policy 'alpha' written.
Writing policy 'beta' from $POLICIES_DIR/beta.hcl...
Policy 'beta' written.
All 2 policies applied." "$(log_lines)"
  assert_eq "the two writes are its only calls" "$POLICY_WRITE alpha -
$POLICY_WRITE beta -" "$(stub_calls kubectl)"
  assert_eq "alpha has the content of its file" 'path "kv/data/alpha" {}' \
    "$(cat "$STUB_DIR/state/alpha.hcl")"
  assert_eq "beta has the content of its file" 'path "kv/data/beta" {}' \
    "$(cat "$STUB_DIR/state/beta.hcl")"
}

@test "the accessor of the kubernetes/management mount replaces the placeholder" {
  policy "$PLACEHOLDER" >"$POLICIES_DIR/tenant.hcl"
  run_script
  assert_eq "the script exits 0" 0 "$status"
  assert_contains "it logs that it found the accessor" "$(log_lines)" "
Resolved kubernetes/management mount accessor for policy templating.
Writing policy 'tenant' from $POLICIES_DIR/tenant.hcl...
"
  assert_eq "it reads the auth mounts before it writes the policy" "$AUTH_LIST
$POLICY_WRITE tenant -" "$(stub_calls kubectl)"
  assert_eq "the policy holds the accessor in both places" "$(policy "$ACCESSOR")" \
    "$(cat "$STUB_DIR/state/tenant.hcl")"
}

@test "a placeholder without a kubernetes/management mount exits 1 before any write" {
  printf 'path "kv/data/alpha" {}\n' >"$POLICIES_DIR/alpha.hcl"
  policy "$PLACEHOLDER" >"$POLICIES_DIR/tenant.hcl"
  stub_on kubectl '* bao auth list -format=json' \
    --out '{"kubernetes/control-plane/":{"accessor":"auth_kubernetes_9"}}'
  run_script
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it logs which accessor is missing and what to run" \
    "=== Applying OpenBao policies from $POLICIES_DIR ===
ERROR: a policy references $PLACEHOLDER but the kubernetes/management auth-mount accessor could not be resolved. Run setup-auth.sh first." \
    "$(log_lines)"
  assert_eq "the list of the auth mounts is its only call" "$AUTH_LIST" "$(stub_calls kubectl)"
}

@test "a directory without a .hcl file exits 1 without a call" {
  printf 'resources: []\n' >"$POLICIES_DIR/kustomization.yaml"
  run_script
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it logs the directory it looked in" "=== Applying OpenBao policies from $POLICIES_DIR ===
ERROR: No .hcl files found in $POLICIES_DIR." "$(log_lines)"
  assert_eq "it makes no call" "" "$(stub_calls kubectl)"
}

@test "a refused write stops the run with its status" {
  printf 'path "kv/data/alpha" {}\n' >"$POLICIES_DIR/alpha.hcl"
  printf 'path "kv/data/beta" {}\n' >"$POLICIES_DIR/beta.hcl"
  stub_on kubectl '* bao policy write alpha -' \
    --exec 'cat >/dev/null; echo "permission denied" >&2; exit 2'
  run_script
  assert_eq "the script exits with the status of kubectl" 2 "$status"
  assert_eq "it neither logs the policy as written nor goes on to the next" \
    "=== Applying OpenBao policies from $POLICIES_DIR ===
Writing policy 'alpha' from $POLICIES_DIR/alpha.hcl..." "$(log_lines)"
  assert_eq "the error of kubectl reaches stderr" "permission denied" "$stderr"
  assert_eq "the refused write is its only call" "$POLICY_WRITE alpha -" "$(stub_calls kubectl)"
}

# check_no_token <state of BAO_TOKEN>
check_no_token() {
  run_script
  assert_nonzero_exit "with BAO_TOKEN $1 the script fails" "$status"
  assert_contains "with BAO_TOKEN $1 stderr names the variable" "$stderr" "BAO_TOKEN must be set"
  assert_eq "with BAO_TOKEN $1 stdout stays empty" "" "$output"
  assert_eq "with BAO_TOKEN $1 it makes no call" "" "$(stub_calls kubectl)"
}

@test "without BAO_TOKEN the script fails without a call" {
  printf 'path "kv/data/alpha" {}\n' >"$POLICIES_DIR/alpha.hcl"
  unset BAO_TOKEN
  check_no_token unset
  export BAO_TOKEN=''
  check_no_token empty
}

@test "without POLICIES_DIR the script writes each policy of the repository" {
  local file writes=''
  unset POLICIES_DIR
  run_script
  assert_eq "the script exits 0" 0 "$status"
  for file in "$BASE"/policies/*.hcl; do
    file="${file##*/}"
    writes="$writes$POLICY_WRITE ${file%.hcl} -"$'\n'
  done
  assert_eq "it logs the number of the policies" \
    "All $(printf '%s' "$writes" | wc -l | tr -d ' ') policies applied." "$(log_lines | tail -n 1)"
  assert_eq "it writes one policy per file" "$(printf '%s' "$writes" | LC_ALL=C sort)" \
    "$(stub_calls kubectl | grep -F ' bao policy write ' | LC_ALL=C sort)"
  assert_file_contains_fixed "the policy of the tenant stores holds the accessor" \
    "$STUB_DIR/state/eso-tenant.hcl" "identity.entity.aliases.$ACCESSOR."
  assert_eq "no policy holds the placeholder" "" \
    "$(grep -l "$PLACEHOLDER" "$STUB_DIR"/state/*.hcl)"
}

@test "OPENBAO_NAMESPACE moves the calls to its namespace" {
  policy "$PLACEHOLDER" >"$POLICIES_DIR/tenant.hcl"
  export OPENBAO_NAMESPACE=bao
  run_script
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it logs that it wrote the policy" "All 1 policies applied." \
    "$(log_lines | tail -n 1)"
  assert_eq "both calls name the namespace" "exec -n bao $BAO auth list -format=json
exec -i -n bao $BAO policy write tenant -" "$(stub_calls kubectl)"
}
