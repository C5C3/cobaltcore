#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-kolla-probe.sh, the reach probe of the brownfield Kolla leg
# (#1951):
#   - a missing probe, any probe but reach (rabbitmq and korc among them), or
#     a second argument exits 2, a missing target.env exits 1 and names the
#     file;
#   - reach writes six rows and no ClusterIP row, keeps writing after a
#     refused connection, and fails on any row that is not ok;
#   - the admin password is on no command line, and its Secret file is mode
#     600.
#
# No test reaches a cluster, a Docker daemon or a network: kubectl and docker
# are fakes whose rules answer each check of the probe program with the line
# the program would print, and the probe pods exist only as the YAML the fake
# of kubectl apply collects in $STUB_DIR/state/applied. The program itself
# runs without a network for a bad call, and against servers on 127.0.0.1 for
# each of its checks.
#
# Usage: bin/bats tests/unit/hack/ci_kolla_probe.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

PROBE_SH="$PROJECT_ROOT/hack/ci-kolla-probe.sh"
PASSWORD="Zq8sPw0rdFromGenpwd"
TAB="$(printf '\t')"
POD_EXEC='exec -i -n kolla-probe kolla-probe -- python3 -'
TOOLBOX='*exec -i -e KOLLA_ADMIN_PASSWORD kolla_toolbox python3 -'

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# kubectl_rules
# kubectl as the probe sees it on a kind cluster whose pod reaches every
# service of the target.
kubectl_rules() {
  stub_on kubectl '*'
  stub_on kubectl 'apply -f -' --exec 'cat >>"$STUB_DIR/state/applied"'
  stub_on kubectl 'get svc kolla-http -n kolla-probe -o jsonpath={.spec.ports\[0\].nodePort}' --out 31234
  stub_on kubectl "$POD_EXEC http-get *" --out "ok${TAB}HTTP 200"
  stub_on kubectl "$POD_EXEC token *" --out "ok${TAB}HTTP 201"
  stub_on kubectl "$POD_EXEC greeting 198.18.0.250 3306" --out "ok${TAB}server 8.0.11"
  stub_on kubectl "$POD_EXEC greeting 198.18.0.10 3306" --out "ok${TAB}server 5.5.5-10.11.10-MariaDB"
  stub_on kubectl "$POD_EXEC memcached *" --out "ok${TAB}VERSION 1.6.24"
}

# docker_rules <node address>
# docker of the runner and, behind exec, of the target: the kind node and the
# toolbox check.
docker_rules() {
  stub_on docker '*'
  stub_on docker 'inspect --format * cobaltcore-control-plane' --out "$1"
  stub_on docker "$TOOLBOX http-get http://$1:31234/" --out "ok${TAB}HTTP 200"
}

setup() {
  export KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  export KIND_CLUSTER=cobaltcore
  unset WAIT_TIMEOUT
  mkdir -p "$KOLLA_WORK"
  target_env 198.18.0.10 198.18.0.250
  local cmd
  for cmd in python3 curl sudo ip; do
    stub_on "$cmd" '*' --rc 97 --err "tripwire: $cmd"
  done
  kubectl_rules
  docker_rules 198.18.0.3
}

# target_env <API address> <VIP> — The target.env hack/ci-kolla-deploy.sh writes.
target_env() {
  printf 'KOLLA_API_ADDRESS=%s\nKOLLA_VIP=%s\nKOLLA_ADMIN_PASSWORD=%s\n' "$1" "$2" "$PASSWORD" \
    >"$KOLLA_WORK/target.env"
}

# run_probe <probe> — Run the script under test with the fakes first on PATH.
run_probe() {
  run with_stubs bash "$PROBE_SH" "$@"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a missing or unknown probe, or a second argument, exits 2" {
  local probe
  run_probe
  assert_eq "no probe exits 2" "2" "$status"
  assert_contains "with an annotation" "$output" "::error::hack/ci-kolla-probe.sh: no probe named"
  for probe in ping rabbitmq korc; do
    run_probe "$probe"
    assert_eq "the probe $probe exits 2" "2" "$status"
    assert_contains "with an annotation" "$output" "::error::hack/ci-kolla-probe.sh: unknown probe '$probe'"
    assert_contains "naming the usage" "$output" "usage: hack/ci-kolla-probe.sh reach"
  done
  run_probe reach korc
  assert_eq "a second argument exits 2" "2" "$status"
  assert_contains "with an annotation" "$output" "::error::hack/ci-kolla-probe.sh: one argument only"
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "reach without target.env exits 1 and names the file" {
  rm "$KOLLA_WORK/target.env"
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_contains "the annotation names the file" "$output" \
    "::error::hack/ci-kolla-probe.sh: $KOLLA_WORK/target.env is missing"
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "a target.env without a password exits 1" {
  printf 'KOLLA_API_ADDRESS=198.18.0.10\nKOLLA_VIP=198.18.0.250\n' >"$KOLLA_WORK/target.env"
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_contains "the annotation names what is missing" "$output" "lacks KOLLA_API_ADDRESS, KOLLA_VIP or KOLLA_ADMIN_PASSWORD"
}

@test "reach with every connection answering writes six ok rows and no ClusterIP row" {
  run_probe reach
  assert_eq "exits 0" "0" "$status"
  assert_eq "the six rows" "pod${TAB}keystone-version${TAB}http://198.18.0.250:5000/v3${TAB}ok${TAB}HTTP 200
pod${TAB}keystone-token${TAB}http://198.18.0.250:5000/v3/auth/tokens${TAB}ok${TAB}HTTP 201
pod${TAB}proxysql${TAB}198.18.0.250:3306${TAB}ok${TAB}server 8.0.11
pod${TAB}mariadb${TAB}198.18.0.10:3306${TAB}ok${TAB}server 5.5.5-10.11.10-MariaDB
pod${TAB}memcached${TAB}198.18.0.10:11211${TAB}ok${TAB}VERSION 1.6.24
target${TAB}nodeport${TAB}http://198.18.0.3:31234/${TAB}ok${TAB}HTTP 200" \
    "$(cat "$KOLLA_OUT/reach.tsv")"
  assert_eq "no clusterip row" "" "$(grep "${TAB}clusterip${TAB}" "$KOLLA_OUT/reach.tsv")"
  assert_eq "no ClusterIP is read" "" "$(stub_calls_matching 'clusterIP')"
  assert_contains "the node address is read on brownfield-kolla" "$(stub_calls docker)" \
    'inspect --format {{with index .NetworkSettings.Networks "brownfield-kolla"}}{{.IPAddress}}{{end}} cobaltcore-control-plane'
  assert_contains "the toolbox is reached through the container" "$(stub_calls docker)" \
    "exec -i -e KOLLA_ADMIN_PASSWORD brownfield-kolla-host docker exec -i -e KOLLA_ADMIN_PASSWORD kolla_toolbox python3 - http-get http://198.18.0.3:31234/"
}

@test "reach with MariaDB refusing fails that row, writes the others and exits 1" {
  stub_on kubectl "$POD_EXEC greeting 198.18.0.10 3306" \
    --out "fail${TAB}ConnectionRefusedError: [Errno 111] Connection refused" --rc 1
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_eq "the MariaDB row fails with the exception" \
    "pod${TAB}mariadb${TAB}198.18.0.10:3306${TAB}fail${TAB}ConnectionRefusedError: [Errno 111] Connection refused" \
    "$(grep "${TAB}mariadb${TAB}" "$KOLLA_OUT/reach.tsv")"
  assert_eq "all six rows are written" "6" "$(grep -c . "$KOLLA_OUT/reach.tsv")"
  assert_contains "an annotation says so" "$output" "::error::hack/ci-kolla-probe.sh: a reachability check failed"
}

@test "reach with the NodePort GET failing exits 1" {
  stub_on docker "$TOOLBOX http-get http://198.18.0.3:31234/" \
    --out "fail${TAB}TimeoutError: timed out" --rc 1
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_eq "the NodePort row is the only failed one" "nodeport" \
    "$(awk -F '\t' '$4 != "ok" { print $2 }' "$KOLLA_OUT/reach.tsv")"
  assert_contains "an annotation says so" "$output" "::error::hack/ci-kolla-probe.sh: a reachability check failed"
}

@test "a check whose kubectl exec fails is a failed row with kubectl's message" {
  stub_on kubectl "$POD_EXEC memcached *" --rc 1 \
    --err 'error: unable to upgrade connection: container not found ("probe")'
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_eq "the row carries the message" \
    "pod${TAB}memcached${TAB}198.18.0.10:11211${TAB}fail${TAB}error: unable to upgrade connection: container not found (\"probe\")" \
    "$(grep "${TAB}memcached${TAB}" "$KOLLA_OUT/reach.tsv")"
}

@test "reach creates locked-down probe pods and a NodePort Service" {
  run_probe reach
  assert_eq "exits 0" "0" "$status"
  local applied
  applied="$(cat "$STUB_DIR/state/applied")"
  assert_contains "the probe pod runs the keystone image" "$applied" "image: ghcr.io/c5c3/keystone:2026.1"
  assert_contains "as the keystone user" "$applied" "runAsUser: 42424"
  assert_contains "without privilege escalation" "$applied" "allowPrivilegeEscalation: false"
  assert_contains "the password comes from the Secret" "$applied" "name: kolla-probe-admin"
  assert_contains "the Service is a NodePort" "$applied" "type: NodePort"
  assert_contains "whose pod serves an empty directory" "$applied" \
    'command: ["python3", "-m", "http.server", "8080", "--directory", "/srv"]'
  assert_contains "mounted from an emptyDir" "$applied" "  volumes:
    - name: empty
      emptyDir: {}"
  assert_contains "the admin Secret comes from a file" "$(stub_calls kubectl)" \
    "create secret generic kolla-probe-admin -n kolla-probe --from-file=password=$KOLLA_WORK/secret-kolla-probe-admin"
}

@test "reach with a kind node without an address on the shared network fails the NodePort row" {
  stub_on docker 'inspect --format * cobaltcore-control-plane' --out ''
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_eq "the row names the network" \
    "target${TAB}nodeport${TAB}http://:31234/${TAB}fail${TAB}the kind node has no address on the network brownfield-kolla" \
    "$(grep "${TAB}nodeport${TAB}" "$KOLLA_OUT/reach.tsv")"
}

@test "the admin password is on no command line" {
  run_probe reach
  assert_eq "no faked call carries it" "" "$(grep -rlF "$PASSWORD" "$STUB_DIR/calls" "$STUB_DIR/calls.log" || true)"
  assert_contains "the log masks it" "$output" "::add-mask::$PASSWORD"
  assert_eq "no measurement file holds it" "" "$(grep -rlF "$PASSWORD" "$KOLLA_OUT" || true)"
  local f="secret-kolla-probe-admin"
  assert_file_exists "$KOLLA_WORK/$f"
  assert_eq "$f, which holds it, is mode 600" "600" \
    "$(stat -c %a "$KOLLA_WORK/$f" 2>/dev/null || stat -f %Lp "$KOLLA_WORK/$f")"
}

@test "the probe program compiles and reports a bad call without a network" {
  require_tool python3
  local program
  program="$(sed -n "/^PROBE_PY=/,/^PY\$/p" "$PROBE_SH" | sed '1,2d;$d')"
  assert_contains "the program is found" "$program" "def main(argv):"
  run python3 -I - bogus <<<"$program"
  assert_eq "an unknown mode exits 2" "2" "$status"
  assert_eq "and says so" "fail${TAB}UsageError: unknown mode 'bogus'" "$output"
  run python3 -I - memcached 127.0.0.1 no-port <<<"$program"
  assert_eq "a check that raises exits 1" "1" "$status"
  assert_starts_with "and names the exception" "$output" "fail${TAB}ValueError: invalid literal for int()"
}

@test "the probe program's checks read real answers from loopback servers" {
  require_tool python3
  sed -n "/^PROBE_PY=/,/^PY\$/p" "$PROBE_SH" | sed '1,2d;$d' >"$BATS_TEST_TMPDIR/probe.py"
  # Serves a Keystone that issues the token t, a MySQL greeting and Memcached
  # on 127.0.0.1, then prints "<case><TAB><exit><TAB><line>" per check.
  cat >"$BATS_TEST_TMPDIR/harness.py" <<'PY'
import contextlib
import http.server
import io
import json
import os
import socket
import socketserver
import sys
import threading

os.environ["KOLLA_ADMIN_PASSWORD"] = "secret"
os.environ["no_proxy"] = os.environ["NO_PROXY"] = "*"
probe = {"__name__": "probe"}
with open(sys.argv[1]) as f:
    exec(compile(f.read(), "probe.py", "exec"), probe)


class Keystone(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, body=None, headers=()):
        data = b"" if body is None else json.dumps(body).encode()
        self.send_response(status)
        for key, value in headers:
            self.send_header(key, value)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/v3":
            return self.reply(200, {"version": {}})
        self.reply(401)

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/v3/auth/tokens":
            if body["auth"]["identity"]["password"]["user"]["password"] != "secret":
                return self.reply(401)
            return self.reply(201, {"token": {}}, [("X-Subject-Token", "t")])
        self.reply(400)


class Greeting(socketserver.BaseRequestHandler):
    def handle(self):
        self.request.sendall(b"\x4a\x00\x00\x00\x0a8.0.11\x00" + b"\x01" * 20)


class Memcached(socketserver.BaseRequestHandler):
    def handle(self):
        if self.request.recv(64) == b"version\r\n":
            self.request.sendall(b"VERSION 1.6.24\r\n")


def serve(server):
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server.server_address[1]


def check(case, *argv):
    out = io.StringIO()
    with contextlib.redirect_stdout(out):
        rc = probe["main"](list(argv))
    print("%s\t%d\t%s" % (case, rc, out.getvalue().rstrip("\n")))


auth = "http://127.0.0.1:%d/v3" % serve(http.server.ThreadingHTTPServer(("127.0.0.1", 0), Keystone))
mysql = str(serve(socketserver.ThreadingTCPServer(("127.0.0.1", 0), Greeting)))
memcached = str(serve(socketserver.ThreadingTCPServer(("127.0.0.1", 0), Memcached)))
closed = socket.socket()
closed.bind(("127.0.0.1", 0))
closed_port = closed.getsockname()[1]
closed.close()

check("version", "http-get", auth)
check("not-200", "http-get", auth + "/nowhere")
check("token", "token", auth)
check("removed", "exists", auth, "services", "here")
check("greeting", "greeting", "127.0.0.1", mysql)
check("memcached", "memcached", "127.0.0.1", memcached)
check("refused", "http-get", "http://127.0.0.1:%d/" % closed_port)
PY
  run python3 -I "$BATS_TEST_TMPDIR/harness.py" "$BATS_TEST_TMPDIR/probe.py"
  assert_eq "the harness exits 0" "0" "$status"
  assert_eq "each check reads the answer it gets" "version${TAB}0${TAB}ok${TAB}HTTP 200
not-200${TAB}1${TAB}fail${TAB}ProbeError: HTTP 401, expected 200
token${TAB}0${TAB}ok${TAB}HTTP 201
removed${TAB}2${TAB}fail${TAB}UsageError: unknown mode 'exists'
greeting${TAB}0${TAB}ok${TAB}server 8.0.11
memcached${TAB}0${TAB}ok${TAB}VERSION 1.6.24" "$(sed '$d' <<<"$output")"
  # The errno text differs between kernels; the URLError is unwrapped.
  assert_starts_with "a closed port names the refused connection" "$(tail -n 1 <<<"$output")" \
    "refused${TAB}1${TAB}fail${TAB}ConnectionRefusedError: "
}
