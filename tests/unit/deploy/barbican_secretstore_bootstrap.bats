#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the three OpenBao bootstrap scripts provision the Barbican secret-store
# leg, and provision it exactly once.
#
#   - setup-secret-engines.sh must mount KV v2 at barbican/ when the engine list
#     lacks it (including on a fresh instance whose list is empty), and must skip
#     the enable when it is already mounted. A second enable on an existing mount
#     is an error, so a re-run of the bootstrap would fail the whole script.
#   - setup-auth.sh must upsert the approle role Barbican's vault_plugin logs in
#     with, bound to the barbican-secretstore policy alone. A second policy on
#     that role widens what a leaked Barbican secret ID reaches.
#   - that policy must exist and grant what the role is bound to. setup-policies.sh
#     derives every policy name from its file basename, so token_policies=
#     barbican-secretstore is a string coupling to a file — a rename on either
#     side leaves the role bound to a policy OpenBao does not have.
#   - write-bootstrap-secrets.sh must seed the proving instance's unseal key when
#     it is missing and NEVER rewrite it. The key is the instance's static seal:
#     a rotated value seals the instance permanently, with no path back to the
#     stored data.
#
# All three scripts are driven with a recording kubectl stub, so nothing touches
# a cluster or an OpenBao. The stub answers the lookups each script makes on the
# way to the behavior under test and appends every invocation to a log file, so
# the assertions can check the exact arguments that reached the pod.
#
# Usage: bin/bats tests/unit/deploy/barbican_secretstore_bootstrap.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

ENGINES_SCRIPT="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/setup-secret-engines.sh"
AUTH_SCRIPT="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/setup-auth.sh"
SEED_SCRIPT="$PROJECT_ROOT/deploy/bases/shared-openbao/bootstrap/write-bootstrap-secrets.sh"
POLICY_FILE="$PROJECT_ROOT/deploy/bases/shared-openbao/policies/barbican-secretstore.hcl"

# The static seal key of the proving OpenBao instance
# (deploy/bases/devstack/infrastructure/openbao-instance.yaml).
UNSEAL_PATH="kv-v2/bootstrap/openstack/openbao-instance/unseal-key"

# A typical engine map of an already-bootstrapped instance, minus barbican/.
ENGINES_WITHOUT_BARBICAN='{"kv-v2/":{},"pki/":{},"database/mariadb/":{}}'
ENGINES_WITH_BARBICAN='{"kv-v2/":{},"pki/":{},"database/mariadb/":{},"barbican/":{}}'
# A fresh instance: no engine is mounted yet.
ENGINES_EMPTY='{}'

# make_kubectl <secrets_json> <readable_kv_path> [<unreadable_kv_path> [<failures>]]
# Declares a recording kubectl fake; stub_calls kubectl prints the argument
# string of every call. The canned answers are the ones the scripts branch on:
#
#   - `bao secrets list` returns <secrets_json>, the engine map
#     setup-secret-engines.sh pipes through `jq -r 'keys[]'`.
#   - `bao auth list` returns an empty map, so setup-auth.sh enables its mounts
#     (the enables themselves are recorded and swallowed).
#   - `bao kv get` succeeds only for <readable_kv_path> — that is the existence
#     probe write_secret_if_missing reads. For <unreadable_kv_path> it fails the
#     way a dropped `kubectl exec` does: every time, or only the first
#     <failures> times, after which that path answers like any other. Every
#     other path reports a miss the way bao does ("No value found at") and is
#     therefore seeded.
#
# Everything else (engine enables, role writes, kv puts, metadata puts) is
# recorded and answered with exit 0, so each script runs to completion.
make_kubectl() {
  local secrets_json="$1" readable_kv_path="$2" unreadable_kv_path="${3:-}" failures="${4:-}"
  local unreachable='error: unable to upgrade connection: container not found ("openbao")'
  stub_on kubectl '*'
  stub_on kubectl '*bao secrets list*' --out-raw "$secrets_json"
  stub_on kubectl '*bao auth list*' --out-raw '{}'
  stub_on kubectl '*bao kv get*' --exec 'echo "No value found at ${!#}" >&2; exit 2'
  if [[ -n "$readable_kv_path" ]]; then
    stub_on kubectl "*bao kv get*${readable_kv_path}*" --out-raw '{"data":{"data":{}}}'
  fi
  if [[ -n "$unreadable_kv_path" && -n "$failures" ]]; then
    stub_on kubectl "*bao kv get*${unreadable_kv_path}*" --err "$unreachable" --rc 1 --times "$failures"
  elif [[ -n "$unreadable_kv_path" ]]; then
    stub_on kubectl "*bao kv get*${unreadable_kv_path}*" --err "$unreachable" --rc 1
  fi
}

# make_failing_kubectl
# A recording kubectl fake whose every invocation fails: the OpenBao pod is
# unreachable.
make_failing_kubectl() {
  stub_on kubectl '*' --rc 1
}

# run_bootstrap <script>
# Runs a bootstrap script with the kubectl fake in front of PATH. Prints the
# combined stdout/stderr; returns the script's exit code. KORC_CONTROLPLANES is
# pinned so a change to the script's default identity cannot move these tests.
run_bootstrap() {
  with_stubs env BAO_TOKEN="dummy-token" KORC_CONTROLPLANES="openstack/controlplane" \
    bash "$1" 2>&1
}

# ---------------------------------------------------------------------------
# Test: the barbican mount is created when it is absent
# ---------------------------------------------------------------------------
@test "setup-secret-engines.sh mounts barbican KV v2 when it is absent" {
  make_kubectl "$ENGINES_WITHOUT_BARBICAN" ""

  local calls
  run run_bootstrap "$ENGINES_SCRIPT"
  calls="$(stub_calls kubectl)"

  assert_contains "the barbican mount is created as KV version 2" \
    "$calls" "bao secrets enable -path=barbican -version=2 kv"
  assert_contains "the created mount is reported" \
    "$output" "KV v2 secret engine enabled at barbican/."
  assert_not_contains "an engine already in the list is not re-enabled" \
    "$calls" "bao secrets enable -path=kv-v2"
}

# ---------------------------------------------------------------------------
# Test: a fresh instance mounts barbican too
# ---------------------------------------------------------------------------
# The engine list of an uninitialized OpenBao is an empty JSON object, which
# `jq -r 'keys[]'` turns into no output at all. A guard reading that as "the
# path is there" would leave the brownfield leg without its mount.
@test "setup-secret-engines.sh mounts barbican KV v2 on an empty engine list" {
  make_kubectl "$ENGINES_EMPTY" ""

  local calls
  run run_bootstrap "$ENGINES_SCRIPT"
  calls="$(stub_calls kubectl)"

  assert_eq "the run succeeds" "0" "$status"
  assert_contains "the barbican mount is created on a fresh instance" \
    "$calls" "bao secrets enable -path=barbican -version=2 kv"
  assert_contains "the other engines are created as well" \
    "$calls" "bao secrets enable -path=kv-v2 -version=2 kv"
}

# ---------------------------------------------------------------------------
# Test: an existing barbican mount is left alone
# ---------------------------------------------------------------------------
@test "setup-secret-engines.sh skips the barbican mount when it exists" {
  make_kubectl "$ENGINES_WITH_BARBICAN" ""

  local calls
  run run_bootstrap "$ENGINES_SCRIPT"
  calls="$(stub_calls kubectl)"

  assert_eq "the re-run succeeds" "0" "$status"
  assert_contains "the skip is logged" \
    "$output" "already enabled at barbican/"
  assert_not_contains "the existing mount is not enabled a second time" \
    "$calls" "bao secrets enable -path=barbican"
}

# ---------------------------------------------------------------------------
# Test: the barbican approle role binds the barbican-secretstore policy alone
# ---------------------------------------------------------------------------
@test "setup-auth.sh writes the barbican AppRole role" {
  make_kubectl "$ENGINES_WITHOUT_BARBICAN" ""

  local role_call role_calls policies
  run run_bootstrap "$AUTH_SCRIPT"
  role_calls="$(stub_calls kubectl | grep -c "auth/approle/role/barbican" || true)"
  role_call="$(stub_calls kubectl | grep "auth/approle/role/barbican" || true)"
  policies="$(printf '%s\n' "$role_call" | tr ' ' '\n' | grep '^token_policies=' || true)"

  assert_eq "the run succeeds" "0" "$status"
  assert_eq "the role is written exactly once" "1" "$role_calls"
  assert_contains "the role is an upsert on the approle mount" \
    "$role_call" "bao write auth/approle/role/barbican"
  assert_eq "the role binds the barbican-secretstore policy and nothing else" \
    "token_policies=barbican-secretstore" "$policies"
  assert_contains "the issued token lives for an hour" "$role_call" "token_ttl=1h"
  assert_contains "the issued token cannot be renewed past four hours" \
    "$role_call" "token_max_ttl=4h"
  # The secret ID carries no use count and no CIDR bound, so its TTL is the only
  # thing bounding a leaked one — 30 days, a window a rotation loop can meet.
  assert_contains "the secret ID expires after 30 days" \
    "$role_call" "secret_id_ttl=720h"
}

# ---------------------------------------------------------------------------
# Test: the policy the barbican role is bound to exists and grants the mount
# ---------------------------------------------------------------------------
# setup-policies.sh names each policy after its file basename, so the role's
# token_policies=barbican-secretstore resolves to this file and nothing else.
@test "the barbican-secretstore policy exists and grants the barbican/ mount" {
  if [[ ! -f "$POLICY_FILE" ]]; then
    fail "$POLICY_FILE does not exist — the role is bound to a policy that is never written"
  fi

  assert_file_matches "the policy grants the KV v2 data path" \
    "$POLICY_FILE" 'path "barbican/data/\*"'
  assert_file_matches "the policy grants the KV v2 metadata path" \
    "$POLICY_FILE" 'path "barbican/metadata/\*"'

  # A DELETE on metadata/ destroys every version of a secret permanently — the
  # one KV v2 operation Barbican's tenant key material has no recovery from.
  local metadata_caps
  metadata_caps="$(sed -n '/path "barbican\/metadata\/\*"/,/}/p' "$POLICY_FILE" \
    | grep 'capabilities' || true)"
  assert_not_contains "the metadata path grants no irreversible delete" \
    "$metadata_caps" '"delete"'
}

# ---------------------------------------------------------------------------
# Test: the unseal key is seeded when it is missing
# ---------------------------------------------------------------------------
@test "write-bootstrap-secrets.sh seeds the unseal key when it is missing" {
  # No path is readable, so every probe reports a miss.
  make_kubectl "$ENGINES_WITHOUT_BARBICAN" ""

  local write_call
  run run_bootstrap "$SEED_SCRIPT"
  write_call="$(stub_calls kubectl | grep "bao kv put" | grep "BAO_KV_PATH=$UNSEAL_PATH" || true)"

  assert_eq "the run succeeds" "0" "$status"
  assert_not_empty "the unseal key is written" "$write_call"
  assert_contains "the key is generated inside the pod, never on the host" \
    "$write_call" "sys/tools/random/32"
  assert_contains "the path travels as an environment variable" \
    "$write_call" "BAO_KV_PATH=$UNSEAL_PATH"
}

# ---------------------------------------------------------------------------
# Test: an existing unseal key is never rewritten
# ---------------------------------------------------------------------------
# A rewrite is unrecoverable: the openbao-operator has already handed the seeded
# value to the proving instance as its static seal, so a second, different key
# leaves the instance sealed for good.
@test "write-bootstrap-secrets.sh never rewrites an existing unseal key" {
  # The unseal key is readable; every other seed path still reports a miss.
  make_kubectl "$ENGINES_WITHOUT_BARBICAN" "$UNSEAL_PATH"

  local puts
  run run_bootstrap "$SEED_SCRIPT"
  puts="$(stub_calls kubectl | grep "bao kv put" || true)"

  assert_eq "the re-run succeeds" "0" "$status"
  assert_contains "the skip is logged for the unseal key" \
    "$output" "Secret '$UNSEAL_PATH' already exists"
  assert_not_contains "the stored key is left untouched" \
    "$puts" "BAO_KV_PATH=$UNSEAL_PATH"
  assert_not_empty "the other bootstrap secrets are still seeded" "$puts"
}

# ---------------------------------------------------------------------------
# Test: a failed existence probe never rewrites the unseal key
# ---------------------------------------------------------------------------
# A probe that fails for any other reason than a missing path says nothing about
# the path. Seeding on it would rewrite a key that may exist, and a second,
# different static-seal key leaves the proving instance sealed for good.
@test "write-bootstrap-secrets.sh never rewrites the unseal key when its probe fails" {
  # The unseal key's probe fails; every other seed path reports a miss.
  make_kubectl "$ENGINES_WITHOUT_BARBICAN" "" "$UNSEAL_PATH"

  local puts
  run run_bootstrap "$SEED_SCRIPT"
  puts="$(stub_calls kubectl | grep "bao kv put" || true)"

  assert_nonzero_exit "the run fails" "$status"
  assert_contains "the failure names the path it could not check" \
    "$output" "could not check whether '$UNSEAL_PATH' exists"
  assert_not_contains "the unseal key is not written" \
    "$puts" "BAO_KV_PATH=$UNSEAL_PATH"
  assert_not_contains "the run does not report success" "$output" "=== Done ==="
}

# ---------------------------------------------------------------------------
# Test: a probe that fails once is retried, and the unseal key is not rewritten
# ---------------------------------------------------------------------------
# A single dropped `kubectl exec` on a loaded node must not end the bootstrap.
# The retry reads the key as present, so the run goes on and leaves it alone.
@test "write-bootstrap-secrets.sh retries a failed probe of the unseal key" {
  # The unseal key's first probe fails; the retry finds the key.
  make_kubectl "$ENGINES_WITHOUT_BARBICAN" "$UNSEAL_PATH" "$UNSEAL_PATH" 1

  local puts
  run run_bootstrap "$SEED_SCRIPT"
  puts="$(stub_calls kubectl | grep "bao kv put" || true)"

  assert_eq "the run succeeds" "0" "$status"
  assert_contains "the failed probe is logged" \
    "$output" "probe of '$UNSEAL_PATH' failed (attempt 1/3)"
  assert_contains "the retry finds the unseal key" \
    "$output" "Secret '$UNSEAL_PATH' already exists"
  assert_not_contains "the stored key is left untouched" \
    "$puts" "BAO_KV_PATH=$UNSEAL_PATH"
}

# ---------------------------------------------------------------------------
# Test: every bootstrap script refuses to run without a token
# ---------------------------------------------------------------------------
@test "the bootstrap scripts refuse to run without BAO_TOKEN" {
  make_failing_kubectl

  local script name
  for script in "$ENGINES_SCRIPT" "$AUTH_SCRIPT" "$SEED_SCRIPT"; do
    name="$(basename "$script")"
    run with_stubs env -u BAO_TOKEN bash "$script"
    soft assert_nonzero_exit "$name exits non-zero without a token" "$status"
    soft assert_contains "$name names the missing token" \
      "$output" "BAO_TOKEN must be set"
  done

  assert_eq "no script reaches the OpenBao pod without a token" \
    "" "$(stub_calls kubectl)"
}

# ---------------------------------------------------------------------------
# Test: an unreachable OpenBao aborts the engine setup
# ---------------------------------------------------------------------------
# The script reads the engine list once, before the first enable, and a list it
# cannot read ends the run there. Reading it as an empty list would send an
# enable for every engine to an OpenBao that may already have them; going on
# past a failed enable would report success for engines that were never created.
@test "setup-secret-engines.sh aborts when OpenBao is unreachable" {
  make_failing_kubectl

  local calls
  run run_bootstrap "$ENGINES_SCRIPT"
  calls="$(stub_calls kubectl)"

  assert_nonzero_exit "the script exits non-zero" "$status"
  assert_contains "the failure names the list it could not read" \
    "$output" "ERROR: could not list the secret engines"
  assert_not_contains "the barbican mount is not attempted after the failure" \
    "$calls" "bao secrets enable -path=barbican"
  assert_not_contains "no further mount is attempted after the failure" \
    "$calls" "bao secrets enable -path=pki"
  assert_not_contains "the run does not report success" "$output" "=== Done ==="
}
