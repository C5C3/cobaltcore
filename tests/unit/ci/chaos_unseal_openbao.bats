#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-chaos/unseal-openbao.sh, which unseals openbao-0 after a
# chaos suite killed or sealed it, against a stub kubectl:
#   - a Ready pod is left alone, and the namespace Chainsaw sets changes none
#     of the calls
#   - a sealed pod gets its unseal keys on stdin, never in an argument
#   - each wait that runs out, a Secret that cannot be read and a missing key
#     end the script
#
# The defaults of setup stand for a running pod that is not Ready and whose
# Secret holds five keys. The exec that writes a key keeps its stdin, as one
# line per key. The sleep stub returns at once, and each read of the clock
# moves it on by one second. A limit of 0 seconds ends a wait at its first
# read. Needs jq and base64.
#
# Usage: bin/bats tests/unit/ci/chaos_unseal_openbao.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/tests/e2e-chaos/unseal-openbao.sh"

# The calls that read the pod and, on a failure, list it.
READ_PHASE='get pod openbao-0 -n shared-services -o jsonpath={.status.phase}'
READ_READY='get pod openbao-0 -n shared-services -o jsonpath={.status.conditions[?(@.type=="Ready")].status}'
LIST_POD='get pod openbao-0 -n shared-services -o wide'

setup() {
  require_tool jq base64
  stub_on sleep '*'
  stub_clock 1
  stub_on kubectl '*{.status.phase}' --out-raw Running
  stub_on kubectl '*{.status.conditions*' --out-raw False
  stub_on kubectl '* -o wide' --out 'the list of the pod'
  stub_on kubectl 'exec -n shared-services openbao-0 -- true'
  stub_on kubectl 'exec -i -n shared-services openbao-0 -- *' \
    --exec '{ cat; echo; } >>"$STUB_DIR/state/keys"; echo "the answer of OpenBao"'
  answer_secret '"a2V5MQ==", "a2V5Mg==", "a2V5Mw==", "a2V5NA==", "a2V5NQ=="'
}

# answer_secret <keys>
# Lets the init output in the Secret hold the JSON strings as unseal keys.
answer_secret() {
  stub_on kubectl 'get secret openbao-init-keys -n shared-services -o jsonpath={.data.init-output}' \
    --out-raw "$(printf '{"unseal_keys_b64": [%s]}' "$1" | base64 | tr -d '\n')"
}

# run_unseal [<VAR=value>...]
# Runs the script with the namespace Chainsaw sets and the given variables,
# and without any other variable it reads. $text holds its stdout without
# the time stamps.
run_unseal() {
  run --separate-stderr with_stubs env -u BAO_NAMESPACE -u POD -u SECRET_NAME -u BAO_ADDR \
    -u VAULT_CACERT -u KEY_THRESHOLD -u POD_RUNNING_TIMEOUT -u BAO_REACHABLE_RETRIES \
    -u BAO_REACHABLE_INTERVAL -u EXEC_READY_TIMEOUT NAMESPACE=openstack "$@" bash "$SCRIPT"
  text="$(sed 's/^\[[-0-9:TZ]*\] unseal-openbao: //' <<<"$output")"
}

# --- (a) a Ready pod ---
@test "a Ready pod is left alone, read in shared-services although NAMESPACE is openstack" {
  stub_on kubectl '*{.status.conditions*' --out-raw True
  run_unseal
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it says that there is nothing to do" \
    "Waiting up to 120s for pod shared-services/openbao-0 to reach phase=Running...
  pod shared-services/openbao-0 is Running
openbao-0 already Ready — nothing to do" "$text"
  assert_eq "it reads the pod in shared-services and runs no exec" \
    "$READ_PHASE
$READ_READY" "$(stub_calls kubectl)"
}

# --- (b) a sealed pod ---
@test "a sealed pod gets three keys on stdin" {
  # Sealed at the start and at the first read after the unseal.
  stub_on kubectl '*{.status.conditions*' --out-raw True
  stub_on kubectl '*{.status.conditions*' --out-raw False --times 2
  run_unseal
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it counts the keys and hides the answers of OpenBao" \
    "Waiting up to 120s for pod shared-services/openbao-0 to reach phase=Running...
  pod shared-services/openbao-0 is Running
openbao-0 is not Ready, applying unseal keys...
Waiting up to 60s for exec into shared-services/openbao-0 to become available...
  exec into shared-services/openbao-0 is available
Reading unseal keys from Secret shared-services/openbao-init-keys...
  applied unseal key 1/3
  applied unseal key 2/3
  applied unseal key 3/3
  waiting for openbao-0 Ready=True after unseal...
openbao-0 is Ready (unsealed)
openbao-0 unsealed successfully" "$text"
  assert_eq "the pod reads the first three keys from stdin" "a2V5MQ==
a2V5Mg==
a2V5Mw==" "$(cat "$STUB_DIR/state/keys")"
  assert_eq "it waited once for the pod to turn Ready" 5 "$(stub_calls sleep)"
}

@test "no call holds an unseal key in an argument" {
  local key write
  stub_on kubectl '*{.status.conditions*' --out-raw True
  stub_on kubectl '*{.status.conditions*' --out-raw False --times 1
  run_unseal
  assert_eq "it exits 0" 0 "$status"
  write='exec -i -n shared-services openbao-0 -- env BAO_ADDR=https://127.0.0.1:8200 VAULT_CACERT=/openbao/tls/ca.crt bao write sys/unseal key=-'
  assert_eq "each of the three writes reads its key from stdin" "$write
$write
$write" "$(stub_calls kubectl | grep '^exec -i ')"
  for key in a2V5MQ== a2V5Mg== a2V5Mw==; do
    soft assert_contains "the pod got the key $key" "$(cat "$STUB_DIR/state/keys")" "$key"
    soft assert_not_contains "no call holds the key $key" "$(stub_calls)" "$key"
  done
}

# --- (c) a pod that never runs ---
@test "a pod that never runs exits 1 with its last phase" {
  stub_on kubectl '*{.status.phase}' --out-raw Pending
  run_unseal POD_RUNNING_TIMEOUT=0
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the pod, the limit and the phase, then lists the pod" \
    "Waiting up to 0s for pod shared-services/openbao-0 to reach phase=Running...
ERROR: pod shared-services/openbao-0 did not reach Running within 0s (last phase: Pending)
the list of the pod" "$text"
  assert_eq "it reads the phase once and goes no further" "$READ_PHASE
$LIST_POD" "$(stub_calls kubectl)"
}

@test "a pod that cannot be read exits 1 with the phase <not found>" {
  stub_on kubectl '*{.status.phase}' --rc 1 --err 'the stub has no such pod'
  run_unseal POD_RUNNING_TIMEOUT=0
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the pod, the limit and the missing phase, then lists the pod" \
    "Waiting up to 0s for pod shared-services/openbao-0 to reach phase=Running...
ERROR: pod shared-services/openbao-0 did not reach Running within 0s (last phase: <not found>)
the list of the pod" "$text"
}

# --- (d) an exec that never works ---
@test "an exec that never works exits 1 before the Secret is read" {
  stub_on kubectl 'exec -n shared-services openbao-0 -- true' --rc 1 --err 'the stub refuses the exec'
  run_unseal EXEC_READY_TIMEOUT=0
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the pod and the limit, then lists the pod" \
    "ERROR: exec into shared-services/openbao-0 did not become available within 0s
the list of the pod" "$(tail -n 2 <<<"$text")"
  assert_eq "it tries one exec and reads no Secret" "$READ_PHASE
$READ_READY
exec -n shared-services openbao-0 -- true
$LIST_POD" "$(stub_calls kubectl)"
}

# --- (e) a Secret without the keys ---
@test "a Secret that cannot be read exits 1" {
  stub_on kubectl 'get secret *' --rc 1 --err 'the stub refuses the read'
  run_unseal
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the Secret" \
    "ERROR: could not read Secret shared-services/openbao-init-keys (was openbao bootstrap run?)" \
    "$(tail -n 1 <<<"$text")"
  assert_eq "it writes no key" "get secret openbao-init-keys -n shared-services -o jsonpath={.data.init-output}" \
    "$(stub_calls kubectl | tail -n 1)"
}

@test "a Secret without the third key exits 1" {
  answer_secret '"a2V5MQ==", "a2V5Mg=="'
  run_unseal
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the index after the two keys the Secret holds" \
    "  applied unseal key 1/3
  applied unseal key 2/3
ERROR: unseal key index 2 missing from Secret" "$(tail -n 3 <<<"$text")"
}

@test "a Secret without an init output exits 1 at the first key" {
  stub_on kubectl 'get secret *'
  run_unseal
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the first index" "ERROR: unseal key index 0 missing from Secret" \
    "$(tail -n 1 <<<"$text")"
  assert_eq "it writes no key" "get secret openbao-init-keys -n shared-services -o jsonpath={.data.init-output}" \
    "$(stub_calls kubectl | tail -n 1)"
}

# --- (f) a pod that stays sealed ---
@test "a pod that is not Ready after the unseal exits 1" {
  run_unseal BAO_REACHABLE_RETRIES=0
  assert_eq "it exits 1" 1 "$status"
  assert_eq "it names the pod and the limit after the last key, then lists the pod" \
    "  applied unseal key 3/3
ERROR: openbao-0 did not become Ready within 0s after unseal
the list of the pod" "$(tail -n 3 <<<"$text")"
}
