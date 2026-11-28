#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/lab-node-ports.sh, the inter-node TCP port check of the
# metal-stack lab:
#   1. The default port spec expands to 65 ports (16514 and 49152-49215), an
#      invalid, out-of-range or empty spec exits 2, the default image is the
#      node probe's pinned one, and an unset image without the probe manifest
#      exits 2 naming both.
#   2. Against two nodes it creates one unprivileged, host-networked listener
#      per node naming every port and one client per ordered pair on the source
#      node aimed at the destination's first InternalIP (six for three nodes),
#      prints one line per pair and exits 0 when every port is open.
#   3. A closed port, an empty client log and a port the listener could not
#      bind even after its retry each exit 1 and name the port, the last with a
#      NOTE: line; a port the listener bound on a retry passes; one node, an
#      unreadable node list, a node without an InternalIP, one whose first
#      InternalIP is IPv6 (the address live migration dials) or not an
#      address, an invalid timeout and listeners that never become Ready exit
#      2; a dual-stack node listing IPv4 first is checked on that address.
#   4. A listener that never reports `listening` exits 2; a client that never
#      finishes is waited for the Pod timeout plus a connect timeout per port,
#      and its ports have no result.
#   5. An earlier run's Pods are deleted before any Pod is created, so their
#      logs are never read; a failed delete or create exits 2.
#   6. The rendered listener and client programs run locally (perl, timeout
#      and bash /dev/tcp) and print what the result parser reads; a port held
#      past the retry is reported as unbound, and a port released during the
#      retry is bound and found open.
#   7. The last kubectl call is the label-selected Pod delete on every path.
#
# The script runs against a recording kubectl stub first on PATH and the real
# jq, which the script requires.
#
# Usage: bin/bats tests/unit/hack/lab_node_ports.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

PORTS_SH="$PROJECT_ROOT/hack/lab-node-ports.sh"
PROBE_MANIFEST="$PROJECT_ROOT/deploy/overlays/metal-stack/probe/node-probe.yaml"

CLEANUP_CALL="kubectl delete pod -n default -l app.kubernetes.io/name=lab-node-ports --ignore-not-found --timeout=60s"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# nodes_json <name>:<ip>... — a `kubectl get nodes -o json` document; an empty
# <ip> leaves the node without an InternalIP.
nodes_json() {
  local entry items=""
  for entry in "$@"; do
    items+="${items:+,}{\"metadata\":{\"name\":\"${entry%%:*}\"},\"status\":{\"addresses\":["
    items+="{\"type\":\"Hostname\",\"address\":\"${entry%%:*}\"}"
    if [ -n "${entry#*:}" ]; then
      items+=",{\"type\":\"InternalIP\",\"address\":\"${entry#*:}\"}"
    fi
    items+="]}}"
  done
  printf '{"items":[%s]}\n' "$items"
}

# client_log <state> [<port> <state>]... — a client log with every default
# port in <state>, except the listed overrides.
client_log() {
  local default="$1" p
  shift
  for p in 16514 $(seq 49152 49215); do
    local state="$default" i
    for (( i = 1; i < $#; i += 2 )); do
      if [ "${!i}" = "$p" ]; then
        local next=$((i + 1))
        state="${!next}"
      fi
    done
    echo "$p $state"
  done
}

# make_stub <dir> [env_var=value...]
# Drops the kubectl rules of an earlier call and declares new ones, for the
# KUBECTL_* and LISTENER_* arguments of this call:
#   get nodes              → <dir>/nodes.json; exit 1 under KUBECTL_NODES_RC
#   delete                 → exit 1 under KUBECTL_DELETE_RC; otherwise removes
#                            leftover, the Pods of an earlier run
#   create -f -            → stdin saved as manifest.<n>; AlreadyExists
#                            while leftover exists, exit 1 under
#                            KUBECTL_CREATE_RC
#   wait                   → exit $KUBECTL_WAIT_RC (default 0)
#   get pod … phase        → $KUBECTL_POD_PHASE (default Succeeded)
#   logs <listener>        → the lines of $LISTENER_LOG_FILE, then `listening`
#                            unless LISTENER_SILENT is set
#   logs <client>          → leftover while it exists, else <dir>/client.log
# leftover and the manifests are files in $STUB_DIR/state.
# shellcheck disable=SC2016 # the bodies expand in the stub
make_stub() {
  local dir="$1" assignment listener_log="" KUBECTL_NODES_RC KUBECTL_DELETE_RC KUBECTL_CREATE_RC \
    KUBECTL_WAIT_RC KUBECTL_POD_PHASE LISTENER_LOG_FILE LISTENER_SILENT
  shift
  for assignment in "$@"; do
    case "$assignment" in KUBECTL_* | LISTENER_*) local "${assignment?}" ;; esac
  done
  rm -rf "$BATS_TEST_TMPDIR/stubs/rules/kubectl"
  stub_on kubectl '*'
  stub_on kubectl 'logs lab-node-ports-client-*' --exec "client_log='$dir/client.log'"'
        dir="$STUB_DIR/state"
        if [ -f "$dir/leftover" ]; then cat "$dir/leftover"; else cat "$client_log"; fi
'
  if [ -n "${LISTENER_LOG_FILE:-}" ]; then listener_log="$(cat "$LISTENER_LOG_FILE")"$'\n'; fi
  if [ -z "${LISTENER_SILENT:-}" ]; then listener_log+=$'listening\n'; fi
  stub_on kubectl 'logs lab-node-ports-listen-*' --out-raw "$listener_log"
  if [ "${KUBECTL_WAIT_RC:-0}" != "0" ]; then
    stub_on kubectl 'wait*' --rc "${KUBECTL_WAIT_RC}" \
      --err "error: timed out waiting for the condition on pods/lab-node-ports-listen-worker-a"
  fi
  stub_on kubectl 'create*' --exec "KUBECTL_CREATE_RC='${KUBECTL_CREATE_RC:-}'"'
    dir="$STUB_DIR/state"
    if [ -f "$dir/leftover" ]; then
      echo "Error from server (AlreadyExists): pods \"lab-node-ports-listen-worker-a\" already exists" >&2
      exit 1
    fi
    if [ -n "${KUBECTL_CREATE_RC:-}" ]; then
      echo "Error from server (Forbidden): pods is forbidden: violates PodSecurity \"restricted:latest\"" >&2
      exit 1
    fi
    n="$(ls "$dir" | grep -c "^manifest\.")"
    cat >"$dir/manifest.$((n + 1))"
'
  if [ -n "${KUBECTL_DELETE_RC:-}" ]; then
    stub_on kubectl 'delete*' --rc 1 \
      --err "Unable to connect to the server: dial tcp 10.128.0.1:443: i/o timeout"
  else
    stub_on kubectl 'delete*' --exec 'rm -f "$STUB_DIR/state/leftover"'
  fi
  stub_on kubectl 'get pod *' --out "${KUBECTL_POD_PHASE:-Succeeded}"
  if [ -n "${KUBECTL_NODES_RC:-}" ]; then
    stub_on kubectl 'get nodes *' --rc 1 --err "error: You must be logged in to the server (Unauthorized)"
  else
    stub_on kubectl 'get nodes *' --out-file "$dir/nodes.json"
  fi
}

# run_check <dir> [env_var=value...]
# Runs hack/lab-node-ports.sh against the stub that make_stub declares for the
# same arguments. Echoes combined output; returns the script's exit status.
run_check() {
  local dir="$1"
  shift
  make_stub "$dir" "$@"
  (
    unset NODE_PORTS_TCP NODE_PORTS_NAMESPACE NODE_PORTS_IMAGE NODE_PORTS_NODE_SELECTOR \
      NODE_PORTS_CONNECT_TIMEOUT NODE_PORTS_BIND_TIMEOUT NODE_PORTS_POD_TIMEOUT
    for assignment in "$@"; do
      case "$assignment" in NODE_PORTS_*) export "${assignment?}" ;; esac
    done
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    bash "$PORTS_SH"
  ) 2>&1
}

setup() {
  holder="" listener=""
  require_tool jq
}

# Ends the processes of test 8 also after a failed check.
teardown() {
  # shellcheck disable=SC2086 # an empty one is no argument
  kill ${holder:-} ${listener:-} 2>/dev/null || true
  common_teardown
}

# setup_case <dir> <client log state> <name>:<ip>...
setup_case() {
  local dir="$1" state="$2"
  shift 2
  nodes_json "$@" >"$dir/nodes.json"
  client_log "$state" >"$dir/client.log"
  make_stub "$dir"
}

# manifests <role> — the saved manifests of <role>, one JSON per line.
manifests() {
  local f
  for f in "$STUB_DIR"/state/manifest.*; do
    [ -f "$f" ] || continue
    jq -c --arg role "$1" 'select(.metadata.labels["lab-node-ports/role"] == $role)' "$f"
  done
}

assert_last_call_is_cleanup() {
  assert_eq "$1: the last kubectl call deletes the labelled Pods" \
    "$CLEANUP_CALL" "$(stub_calls | tail -n1)"
}

# ---------------------------------------------------------------------------
# Test 1: the defaults
# ---------------------------------------------------------------------------
@test "default ports and image" {
  local tmp out
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  out="$(bash -c 'source "$1"; expand_ports "16514 49152-49215"' _ "$PORTS_SH")"
  assert_eq "the default spec expands to 65 ports" "65" "$(wc -w <<<"$out" | tr -d ' ')"
  assert_eq "the list starts with 16514 49152 and ends with 49215" "16514 49152" "$(cut -d' ' -f1-2 <<<"$out")"
  assert_eq "the list ends with 49215" "49215" "$(tr ' ' '\n' <<<"$out" | tail -n1)"
  assert_eq "the default spec is 16514 49152-49215" "16514 49152-49215" \
    "$(unset NODE_PORTS_TCP; bash -c 'source "$1"; printf "%s" "$NODE_PORTS_TCP"' _ "$PORTS_SH")"

  run bash -c 'source "$1"; expand_ports "16514 49215-49152"' _ "$PORTS_SH"
  assert_eq "a backwards range exits 2" "2" "$status"
  assert_contains "and names the entry" "$output" "'49215-49152'"
  run bash -c 'source "$1"; expand_ports "libvirt"' _ "$PORTS_SH"
  assert_eq "a non-numeric entry exits 2" "2" "$status"
  run bash -c 'source "$1"; expand_ports "0"' _ "$PORTS_SH"
  assert_eq "port 0 exits 2" "2" "$status"
  assert_contains "port 0 is outside the port range" "$output" "'0' is outside 1-65535"
  run bash -c 'source "$1"; expand_ports "65000-65536"' _ "$PORTS_SH"
  assert_eq "a range ending at 65536 exits 2" "2" "$status"
  run bash -c 'source "$1"; expand_ports ""' _ "$PORTS_SH"
  assert_eq "an empty spec exits 2" "2" "$status"
  assert_contains "says it names no port" "$output" "NODE_PORTS_TCP names no port"

  local pinned
  pinned="$(grep -oE 'image: [^ ]+' "$PROBE_MANIFEST" | head -n1 | cut -d' ' -f2)"
  assert_not_empty "the probe manifest pins an image" "$pinned"
  assert_eq "the default image is the probe's pin" "$pinned" \
    "$(unset NODE_PORTS_IMAGE; bash -c 'source "$1"; resolve_image' _ "$PORTS_SH")"
  assert_eq "NODE_PORTS_IMAGE overrides the pin" "example.org/tools:1" \
    "$(NODE_PORTS_IMAGE=example.org/tools:1 bash -c 'source "$1"; resolve_image' _ "$PORTS_SH")"

  run env -u NODE_PORTS_IMAGE bash -c 'source "$1"; REPO_ROOT="$2"; resolve_image' _ "$PORTS_SH" "$tmp"
  assert_eq "an unset image without the probe manifest exits 2" "2" "$status"
  assert_contains "the error names both" "$output" \
    "NODE_PORTS_IMAGE is unset and deploy/overlays/metal-stack/probe/node-probe.yaml is missing"
}

# ---------------------------------------------------------------------------
# Test 2: two nodes, every port open
# ---------------------------------------------------------------------------
@test "two nodes with every port open" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  setup_case "$tmp" open worker-a:10.128.44.10 worker-b:10.128.44.11

  run run_check "$tmp"
  assert_eq "exits 0 when every port is open" "0" "$status"
  assert_contains "prints the a -> b line" "$output" \
    "worker-a (10.128.44.10) -> worker-b (10.128.44.11): 65/65 open"
  assert_contains "prints the b -> a line" "$output" \
    "worker-b (10.128.44.11) -> worker-a (10.128.44.10): 65/65 open"

  local listeners clients
  listeners="$(manifests listener)"
  clients="$(manifests client)"
  assert_eq "one listener per node" "2" "$(grep -c . <<<"$listeners")"
  assert_eq "one client per ordered pair" "2" "$(grep -c . <<<"$clients")"
  assert_eq "every Pod is host-networked" "true true true true" \
    "$(printf '%s\n%s\n' "$listeners" "$clients" | jq -r '.spec.hostNetwork' | tr '\n' ' ' | sed 's/ $//')"
  assert_eq "the listeners sit on their nodes" "worker-a worker-b" \
    "$(jq -r '.spec.nodeName' <<<"$listeners" | tr '\n' ' ' | sed 's/ $//')"
  assert_not_contains "no Pod is privileged" "$listeners$clients" "privileged"
  assert_eq "no container keeps a capability" "ALL" \
    "$(jq -r '.spec.containers[0].securityContext.capabilities.drop[]' <<<"$listeners" | sort -u)"
  assert_eq "the listeners run as non-root" "true" \
    "$(jq -r '.spec.securityContext.runAsNonRoot' <<<"$listeners" | sort -u)"
  assert_eq "no Pod mounts a ServiceAccount token" "false" \
    "$(printf '%s\n%s\n' "$listeners" "$clients" | jq -r '.spec.automountServiceAccountToken' | sort -u)"
  assert_eq "the listener command names all 65 ports" "65" \
    "$(jq -r '.spec.containers[0].command[5:] | length' <<<"$listeners" | sort -u)"
  assert_eq "the listener command passes the default bind retry timeout in front of the ports" "10" \
    "$(jq -r '.spec.containers[0].command[4]' <<<"$listeners" | sort -u)"
  assert_eq "the listener command runs perl" "perl" \
    "$(jq -r '.spec.containers[0].command[0]' <<<"$listeners" | sort -u)"

  local a_to_b
  a_to_b="$(jq -c 'select(.metadata.name == "lab-node-ports-client-worker-a-worker-b")' <<<"$clients")"
  assert_eq "the a -> b client runs on a" "worker-a" "$(jq -r '.spec.nodeName' <<<"$a_to_b")"
  assert_contains "the a -> b client connects to b's InternalIP" \
    "$(jq -r '.spec.containers[0].command[2]' <<<"$a_to_b")" "/dev/tcp/10.128.44.11/"
  assert_last_call_is_cleanup "all open"

  rm -f "$STUB_DIR"/state/manifest.*
  run run_check "$tmp" NODE_PORTS_BIND_TIMEOUT=3
  assert_eq "NODE_PORTS_BIND_TIMEOUT sets the listener's retry timeout" "3" \
    "$(manifests listener | jq -r '.spec.containers[0].command[4]' | sort -u)"
}

# ---------------------------------------------------------------------------
# Test 3: three nodes
# ---------------------------------------------------------------------------
@test "three nodes make six ordered pairs" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  setup_case "$tmp" open worker-a:10.128.44.10 worker-b:10.128.44.11 worker-c:10.128.44.12

  run run_check "$tmp"
  assert_eq "exits 0" "0" "$status"
  assert_eq "three listeners" "3" "$(manifests listener | grep -c .)"
  assert_eq "six clients" "6" "$(manifests client | grep -c .)"
  assert_eq "six result lines" "6" "$(grep -c ': 65/65 open$' <<<"$output")"
}

# ---------------------------------------------------------------------------
# Test 4: a closed port, an empty log and an unbound port fail the run
# ---------------------------------------------------------------------------
@test "a closed port, an empty client log and an unbound port exit 1" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  setup_case "$tmp" open worker-a:10.128.44.10 worker-b:10.128.44.11

  client_log open 16514 closed >"$tmp/client.log"
  run run_check "$tmp"
  assert_eq "a closed port exits 1" "1" "$status"
  assert_contains "the line names the closed port" "$output" \
    "worker-a (10.128.44.10) -> worker-b (10.128.44.11): 64/65 open, closed: 16514"
  assert_not_contains "a closed port prints no NOTE: about an untested port" "$output" "NOTE:"
  assert_last_call_is_cleanup "closed port"

  stub_calls_clear
  : >"$tmp/client.log"
  run run_check "$tmp"
  assert_eq "an empty client log exits 1" "1" "$status"
  assert_contains "every port counts as no result" "$output" "0/65 open, no result: 16514 49152"

  stub_calls_clear
  client_log open 49160 closed >"$tmp/client.log"
  printf 'bind failed 49160\n' >"$tmp/listener.log"
  run run_check "$tmp" LISTENER_LOG_FILE="$tmp/listener.log"
  assert_eq "a port the listener could not bind exits 1" "1" "$status"
  assert_contains "it is reported as unbound, not closed" "$output" "64/65 open, listener bind failed: 49160"
  assert_contains "a NOTE: says the port was not tested and names the retry timeout and the restart" "$output" \
    "NOTE: a port reported as 'listener bind failed' was held by another socket on its node for 10s and was not tested; set NODE_PORTS_BIND_TIMEOUT to wait longer, or restart the process that holds the port (Node port check in docs/reference/infrastructure/infrastructure-manifests.md says how to find it)."
}

# ---------------------------------------------------------------------------
# Test 4b: a port the listener bound on a retry passes
# ---------------------------------------------------------------------------
@test "a port the listener bound on a retry is tested like any other" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  setup_case "$tmp" open worker-a:10.128.44.10 worker-b:10.128.44.11

  printf 'bind retry 49160\n' >"$tmp/listener.log"
  run run_check "$tmp" LISTENER_LOG_FILE="$tmp/listener.log"
  assert_eq "a port bound on a retry exits 0" "0" "$status"
  assert_contains "the a -> b line counts it open" "$output" \
    "worker-a (10.128.44.10) -> worker-b (10.128.44.11): 65/65 open"
  assert_contains "the b -> a line counts it open" "$output" \
    "worker-b (10.128.44.11) -> worker-a (10.128.44.10): 65/65 open"
  assert_not_contains "a 'bind retry' line is not read as a failed bind" "$output" "listener bind failed"
  assert_not_contains "and prints no NOTE:" "$output" "NOTE:"
}

# ---------------------------------------------------------------------------
# Test 5: cluster errors exit 2
# ---------------------------------------------------------------------------
@test "one node, an unreadable node list, a bad InternalIP and unready listeners exit 2" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  setup_case "$tmp" open worker-a:10.128.44.10
  run run_check "$tmp"
  assert_eq "one node exits 2" "2" "$status"
  assert_contains "says it needs two" "$output" "the check needs at least two nodes, found 1"
  assert_eq "no Pod is created" "" "$(manifests listener)"
  assert_last_call_is_cleanup "one node"

  stub_calls_clear
  nodes_json worker-a:10.128.44.10 worker-b: >"$tmp/nodes.json"
  run run_check "$tmp"
  assert_eq "a node without an InternalIP exits 2" "2" "$status"
  assert_contains "names the node" "$output" "node worker-b reports no InternalIP"
  assert_last_call_is_cleanup "no InternalIP"

  stub_calls_clear
  run run_check "$tmp" KUBECTL_NODES_RC=1
  assert_eq "an unreadable node list exits 2" "2" "$status"
  assert_contains "says the nodes cannot be listed" "$output" "cannot list the nodes"

  # A node writes its own status, and the address is spliced into the client's
  # shell command.
  stub_calls_clear
  jq -n '{items: [
    {metadata: {name: "worker-a"}, status: {addresses: [{type: "InternalIP", address: "10.128.44.10"}]}},
    {metadata: {name: "worker-b"}, status: {addresses: [{type: "InternalIP", address: "10.128.44.11\"; touch /tmp/owned; \""}]}}
  ]}' >"$tmp/nodes.json"
  run run_check "$tmp"
  assert_eq "an InternalIP that is not an address exits 2" "2" "$status"
  assert_contains "names the node" "$output" "node worker-b reports an InternalIP that is not an address"
  assert_eq "no Pod is created for it" "" "$(manifests client)"
  assert_last_call_is_cleanup "not an address"

  # The listener binds 0.0.0.0, so an IPv6 address would report every port
  # closed.
  stub_calls_clear
  nodes_json worker-a:fd00::a worker-b:fd00::b >"$tmp/nodes.json"
  run run_check "$tmp"
  assert_eq "IPv6-only nodes exit 2" "2" "$status"
  assert_contains "names the node and the listener's family" "$output" \
    "node worker-a's first InternalIP is IPv6; live migration targets it (status.hostIP) and the listener binds IPv4 only"
  assert_eq "no Pod is created for them" "" "$(manifests listener)"
  assert_last_call_is_cleanup "IPv6 only"

  # Live migration dials status.hostIP, the node's first InternalIP of either
  # family: an IPv4 address behind it would pass on a path migration never
  # takes.
  stub_calls_clear
  jq -n '{items: [
    {metadata: {name: "worker-a"}, status: {addresses: [{type: "InternalIP", address: "fd00::a"}, {type: "InternalIP", address: "10.128.44.10"}]}},
    {metadata: {name: "worker-b"}, status: {addresses: [{type: "InternalIP", address: "fd00::b"}, {type: "InternalIP", address: "10.128.44.11"}]}}
  ]}' >"$tmp/nodes.json"
  run run_check "$tmp"
  assert_eq "dual-stack nodes listing IPv6 first exit 2" "2" "$status"
  assert_contains "names the node and the address migration dials" "$output" \
    "node worker-a's first InternalIP is IPv6; live migration targets it (status.hostIP)"
  assert_eq "no Pod is created for them" "" "$(manifests listener)"
  assert_last_call_is_cleanup "dual-stack IPv6 first"

  stub_calls_clear
  jq -n '{items: [
    {metadata: {name: "worker-a"}, status: {addresses: [{type: "InternalIP", address: "10.128.44.10"}, {type: "InternalIP", address: "fd00::a"}]}},
    {metadata: {name: "worker-b"}, status: {addresses: [{type: "InternalIP", address: "10.128.44.11"}, {type: "InternalIP", address: "fd00::b"}]}}
  ]}' >"$tmp/nodes.json"
  run run_check "$tmp"
  assert_eq "dual-stack nodes listing IPv4 first exit 0" "0" "$status"
  assert_contains "and are checked on their IPv4 InternalIPs" "$output" \
    "worker-a (10.128.44.10) -> worker-b (10.128.44.11): 65/65 open"
  assert_contains "the client connects to the IPv4 address" \
    "$(manifests client | jq -r 'select(.metadata.name == "lab-node-ports-client-worker-a-worker-b") | .spec.containers[0].command[2]')" \
    "/dev/tcp/10.128.44.11/"

  stub_calls_clear
  rm -f "$STUB_DIR"/state/manifest.*
  nodes_json worker-a:10.128.44.10 worker-b:10.128.44.11 >"$tmp/nodes.json"
  run run_check "$tmp" KUBECTL_WAIT_RC=1
  assert_eq "listeners that never become Ready exit 2" "2" "$status"
  assert_contains "quotes the wait's error" "$output" "timed out waiting for the condition"
  assert_last_call_is_cleanup "unready listeners"

  stub_calls_clear
  run run_check "$tmp" NODE_PORTS_NODE_SELECTOR=lab/role=hypervisor
  assert_contains "NODE_PORTS_NODE_SELECTOR is passed to the node list" \
    "$(stub_calls)" "kubectl get nodes -l lab/role=hypervisor -o json"

  run run_check "$tmp" NODE_PORTS_CONNECT_TIMEOUT=0
  assert_eq "a zero connect timeout exits 2" "2" "$status"

  run run_check "$tmp" NODE_PORTS_BIND_TIMEOUT=0
  assert_eq "a zero bind retry timeout exits 2" "2" "$status"
  assert_contains "says it is not a number of seconds" "$output" \
    "NODE_PORTS_BIND_TIMEOUT='0' is not a positive number of seconds"
  run run_check "$tmp" NODE_PORTS_BIND_TIMEOUT=abc
  assert_eq "a non-numeric bind retry timeout exits 2" "2" "$status"
  assert_contains "says it is not a number of seconds" "$output" \
    "NODE_PORTS_BIND_TIMEOUT='abc' is not a positive number of seconds"
}

# ---------------------------------------------------------------------------
# Test 6: a silent listener and a client that never finishes
# ---------------------------------------------------------------------------
@test "a silent listener exits 2, a client that never finishes has no result" {
  local tmp started
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  setup_case "$tmp" open worker-a:10.128.44.10 worker-b:10.128.44.11

  started=$SECONDS
  run run_check "$tmp" LISTENER_SILENT=1 NODE_PORTS_POD_TIMEOUT=1 NODE_PORTS_BIND_TIMEOUT=3
  assert_eq "a listener that never reports 'listening' exits 2" "2" "$status"
  assert_contains "names the listener" "$output" \
    "listener lab-node-ports-listen-worker-a never reported 'listening'"
  assert_gte "the listener wait is the Pod timeout plus the bind retry timeout" \
    "$((SECONDS - started))" 4
  assert_eq "no client is created" "" "$(manifests client)"
  assert_last_call_is_cleanup "silent listener"

  # Two ports at one second each on top of the one-second Pod timeout: a client
  # that drops every packet needs the whole scan before it can finish.
  stub_calls_clear
  : >"$tmp/client.log"
  run run_check "$tmp" KUBECTL_POD_PHASE=Pending NODE_PORTS_TCP="16514 16515" \
    NODE_PORTS_POD_TIMEOUT=1 NODE_PORTS_CONNECT_TIMEOUT=1
  assert_eq "a client that never finishes exits 1" "1" "$status"
  assert_contains "the client wait is the Pod timeout plus a connect timeout per port" "$output" \
    "WARNING: Pod lab-node-ports-client-worker-a-worker-b did not finish within 3s (phase 'Pending')."
  assert_contains "its ports have no result" "$output" "0/2 open, no result: 16514 16515"
  assert_last_call_is_cleanup "unfinished client"
}

# ---------------------------------------------------------------------------
# Test 7: the Pods of an earlier run
# ---------------------------------------------------------------------------
@test "an earlier run's Pods are deleted first and never read" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  setup_case "$tmp" open worker-a:10.128.44.10 worker-b:10.128.44.11

  # The earlier run found every port open; the network has changed since.
  client_log open >"$STUB_DIR/state/leftover"
  client_log open 16514 closed >"$tmp/client.log"
  run run_check "$tmp"
  assert_eq "this run's closed port fails the run" "1" "$status"
  assert_contains "the line reports this run's result" "$output" \
    "worker-a (10.128.44.10) -> worker-b (10.128.44.11): 64/65 open, closed: 16514"
  assert_eq "the first kubectl delete waits for the earlier Pods, before any create" \
    "kubectl delete pod -n default -l app.kubernetes.io/name=lab-node-ports --ignore-not-found --wait --timeout=120s" \
    "$(stub_calls_matching '^kubectl (delete|create) ' | head -n1)"
  assert_last_call_is_cleanup "earlier run"

  stub_calls_clear
  rm -f "$STUB_DIR"/state/manifest.*
  run run_check "$tmp" KUBECTL_DELETE_RC=1
  assert_eq "an earlier run's Pods that cannot be deleted exit 2" "2" "$status"
  assert_contains "says so" "$output" "cannot remove the Pods of an earlier run"
  assert_eq "no Pod is created" "" "$(manifests listener)"

  stub_calls_clear
  run run_check "$tmp" KUBECTL_CREATE_RC=1
  assert_eq "Pods that cannot be created exit 2" "2" "$status"
  assert_contains "names the listener create" "$output" "cannot create the listener Pods"
  assert_last_call_is_cleanup "create refused"
}

# ---------------------------------------------------------------------------
# Test 8: the rendered programs run
# ---------------------------------------------------------------------------

# command_of <role> — the container command of the first <role> manifest,
# one argument per NUL-terminated record.
command_of() {
  manifests "$1" | head -n1 | jq -j '.spec.containers[0].command[] | . + "\u0000"'
}

# wait_for_line <file> <line> — up to ten seconds for <line> to appear in <file>.
wait_for_line() {
  local i
  for (( i = 0; i < 100; i++ )); do
    if grep -qx -- "$2" "$1" 2>/dev/null; then
      return 0
    fi
    sleep 0.1
  done
  return 1
}

@test "the rendered listener and client run and print what the parser reads" {
  require_tool perl timeout

  # holder and listener are no locals, because teardown reads them.
  local tmp p1 p2 p3 p4 arg lcmd=() ccmd=()
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"

  # Two ports free right now; p2 is then held by another socket, so the
  # listener's bind of it fails the way a port an outgoing connection holds does.
  read -r p1 p2 < <(perl -MIO::Socket::INET -e '
    my @s = map { IO::Socket::INET->new(LocalAddr => "127.0.0.1", LocalPort => 0, Listen => 1) or die "bind: $!" } 1 .. 2;
    print join(" ", map { $_->sockport } @s), "\n"')
  perl -MIO::Socket::INET -e '
    my $s = IO::Socket::INET->new(LocalAddr => "0.0.0.0", LocalPort => $ARGV[0], Proto => "tcp", Listen => 1)
      or die "hold: $!";
    $| = 1; print "held\n"; sleep 60' "$p2" >"$tmp/holder.log" 2>&1 3>&- &
  holder=$!
  wait_for_line "$tmp/holder.log" held

  # p2 stays held, and wait_for_line allows ten seconds for `listening`.
  setup_case "$tmp" open worker-a:127.0.0.1 worker-b:127.0.0.1
  run run_check "$tmp" NODE_PORTS_TCP="$p1 $p2" NODE_PORTS_BIND_TIMEOUT=1
  while IFS= read -r -d '' arg; do lcmd+=("$arg"); done < <(command_of listener)
  while IFS= read -r -d '' arg; do ccmd+=("$arg"); done < <(command_of client)

  "${lcmd[@]}" >"$tmp/listener.log" 2>&1 3>&- &
  listener=$!
  wait_for_line "$tmp/listener.log" listening
  assert_eq "the listener prints 'listening' once every bind was tried" "listening" \
    "$(grep -x listening "$tmp/listener.log")"
  assert_eq "the listener names the port it could not bind after the retry, then listens" \
    "bind failed $p2"$'\n'"listening" \
    "$(grep -x -e "bind failed $p2" -e listening "$tmp/listener.log")"
  assert_eq "the listener binds the free port" "" "$(grep -x "bind failed $p1" "$tmp/listener.log")"

  "${ccmd[@]}" >"$tmp/client.log" 2>&1
  assert_eq "the client prints '<port> open' for a listening port" "$p1 open" \
    "$(grep -x "$p1 open" "$tmp/client.log")"
  run run_check "$tmp" NODE_PORTS_TCP="$p1 $p2" LISTENER_LOG_FILE="$tmp/listener.log"
  assert_eq "the parser reads the programs' output as all open" "0" "$status"
  assert_contains "and reports both ports" "$output" "worker-a (127.0.0.1) -> worker-b (127.0.0.1): 2/2 open"

  kill "$listener" "$holder" 2>/dev/null
  wait "$listener" "$holder" 2>/dev/null || true
  listener=""
  holder=""
  "${ccmd[@]}" >"$tmp/client.log" 2>&1
  assert_eq "the client prints '<port> closed' once nothing listens" "$p1 closed" \
    "$(grep -x "$p1 closed" "$tmp/client.log")"
  run run_check "$tmp" NODE_PORTS_TCP="$p1 $p2" LISTENER_LOG_FILE="$tmp/listener.log"
  assert_eq "the parser fails the run on the closed ports" "1" "$status"
  assert_contains "and tells the closed port from the unbound one" "$output" \
    "0/2 open, closed: $p1, listener bind failed: $p2"

  # Two more free ports; p4 is held while the listener starts and released
  # during its retry, the way an outgoing connection ends.
  read -r p3 p4 < <(perl -MIO::Socket::INET -e '
    my @s = map { IO::Socket::INET->new(LocalAddr => "127.0.0.1", LocalPort => 0, Listen => 1) or die "bind: $!" } 1 .. 2;
    print join(" ", map { $_->sockport } @s), "\n"')
  perl -MIO::Socket::INET -e '
    my $s = IO::Socket::INET->new(LocalAddr => "0.0.0.0", LocalPort => $ARGV[0], Proto => "tcp", Listen => 1)
      or die "hold: $!";
    $| = 1; print "held\n"; sleep 60' "$p4" >"$tmp/holder-retry.log" 2>&1 3>&- &
  holder=$!
  wait_for_line "$tmp/holder-retry.log" held

  rm -f "$STUB_DIR"/state/manifest.*
  run run_check "$tmp" NODE_PORTS_TCP="$p3 $p4" NODE_PORTS_BIND_TIMEOUT=10
  lcmd=()
  ccmd=()
  while IFS= read -r -d '' arg; do lcmd+=("$arg"); done < <(command_of listener)
  while IFS= read -r -d '' arg; do ccmd+=("$arg"); done < <(command_of client)

  "${lcmd[@]}" >"$tmp/listener-retry.log" 2>&1 3>&- &
  listener=$!
  wait_for_line "$tmp/listener-retry.log" "bind retry $p4"
  kill "$holder" 2>/dev/null || true
  wait "$holder" 2>/dev/null || true
  holder=""
  wait_for_line "$tmp/listener-retry.log" listening
  assert_eq "the listener retries a port another socket holds" "bind retry $p4" \
    "$(grep -x "bind retry $p4" "$tmp/listener-retry.log" | head -n 1)"
  assert_eq "the listener prints 'listening' once the retried port is bound" "listening" \
    "$(grep -x listening "$tmp/listener-retry.log")"
  assert_eq "the listener reports no failed bind" "" \
    "$(grep '^bind failed' "$tmp/listener-retry.log")"
  "${ccmd[@]}" >"$tmp/client-retry.log" 2>&1
  assert_eq "the client finds the retried port open" "$p4 open" \
    "$(grep -x "$p4 open" "$tmp/client-retry.log")"
}
