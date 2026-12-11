#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify tests/e2e-brownfield-kolla/load.py, the load of the brownfield Kolla
# leg (#1951):
#   1. load.py run, against a stub Keystone on 127.0.0.1: the three streams
#      reach READY, the validate stream issues one token before it validates
#      it, and the stop file ends the run with DONE; a 401 to the application
#      credential, and a closed port, are records and no exit; any other
#      exception ends the run with exit 1, its traceback and no DONE; a
#      missing password or secret exits 2 before any request; no line
#      carries the password, the secret or an issued token, even when an
#      error body echoes the secret.
#   2. load.py evaluate, on hand-written logs: a clean log exits 0 and writes
#      the summary, each violation exits 1 with its FAIL line, and each input
#      error exits 2.
#
# The stub is written to the scratch directory and run with the runner's
# python3, which is also the interpreter load.py runs with here.
#
# Usage: bin/bats tests/unit/ci/brownfield_kolla_load.bats

load '../../lib/bats/common'

LOAD_PY="$PROJECT_ROOT/tests/e2e-brownfield-kolla/load.py"

PASSWORD="pw-s3cret-value"
SECRET="ac-s3cret-value"

setup() {
  require_tool python3
  TMP_DIR="$BATS_TEST_TMPDIR"
  STUB_PID=""
  RUN_PID=""

  cat >"$TMP_DIR/stub_keystone.py" <<'PY'
"""A stub of the two Keystone calls load.py makes.

POST /v3/auth/tokens answers 201 with a fresh X-Subject-Token for the right
password or application credential secret, and 401 otherwise; with
STUB_APPCRED_STATUS=401 it answers 401 to every application credential login,
with the secret it got in the body. GET /v3/auth/tokens answers 200 when both
headers name one token it issued. Every request is appended to requests.log,
a GET with the token it validates, and every token it issued to tokens.log.
"""
import json
import os
import sys
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DIR = os.path.dirname(os.path.abspath(sys.argv[1]))
PASSWORD = os.environ["STUB_PASSWORD"]
SECRET = os.environ["STUB_SECRET"]
APPCRED_STATUS = int(os.environ.get("STUB_APPCRED_STATUS", "201"))
ISSUED = set()


def log(name, line):
    with open(os.path.join(DIR, name), "a") as fh:
        fh.write(line + "\n")


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def answer(self, status, body=b"", headers=None):
        self.send_response(status)
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        identity = data["auth"]["identity"]
        method = identity["methods"][0]
        log("requests.log", f"POST {self.path} {method}")
        if method == "password":
            ok = identity["password"]["user"]["password"] == PASSWORD
            echo = ""
        else:
            got = identity["application_credential"]["secret"]
            ok = got == SECRET and APPCRED_STATUS == 201
            echo = got
        if not ok:
            body = json.dumps({"error": {"code": 401, "title": "Unauthorized",
                                         "message": f"no login with {echo}"}})
            self.answer(401, body.encode())
            return
        token = "tok-" + uuid.uuid4().hex
        ISSUED.add(token)
        log("tokens.log", token)
        self.answer(201, b"{}", {"X-Subject-Token": token})

    def do_GET(self):
        auth = self.headers.get("X-Auth-Token")
        log("requests.log", f"GET {self.path} {auth}")
        subject = self.headers.get("X-Subject-Token")
        if auth in ISSUED and auth == subject:
            self.answer(200, b"{}")
        else:
            self.answer(404, b"{}")


server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(sys.argv[1] + ".tmp", "w") as fh:
    fh.write(str(server.server_address[1]))
os.rename(sys.argv[1] + ".tmp", sys.argv[1])
server.serve_forever()
PY
}

teardown() {
  local pid
  for pid in "$STUB_PID" "$RUN_PID"; do
    if [ -n "$pid" ]; then
      kill "$pid" 2>/dev/null || true
    fi
  done
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# start_stub [VAR=value...] — start the stub Keystone; KEYSTONE is its root.
start_stub() {
  # 3>&- keeps the stub off the descriptor bats waits on.
  env STUB_PASSWORD="$PASSWORD" STUB_SECRET="$SECRET" "$@" \
    python3 -I "$TMP_DIR/stub_keystone.py" "$TMP_DIR/port" 3>&- &
  STUB_PID=$!
  wait_for "the stub's port" 10 test -f "$TMP_DIR/port"
  KEYSTONE="http://127.0.0.1:$(cat "$TMP_DIR/port")/v3"
}

# A free localhost port nobody listens on.
closed_port() {
  python3 -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'
}

# start_run <keystone> [VAR=value...] — start load.py run in the background
# with the password and the secret; RUN_OUT, RUN_ERR, RUN_STOP and RUN_PID
# name its files and process.
start_run() {
  local keystone="$1"
  shift
  RUN_OUT="$TMP_DIR/run.out"
  RUN_ERR="$TMP_DIR/run.err"
  RUN_STOP="$TMP_DIR/run.stop"
  rm -f "$RUN_STOP"
  env LOAD_PASSWORD="$PASSWORD" LOAD_APP_CREDENTIAL_SECRET="$SECRET" "$@" \
    python3 -I "$LOAD_PY" run --keystone "$keystone" \
    --user brownfield-user --user-domain brownfield \
    --project brownfield-app --project-domain brownfield \
    --app-credential brownfield-load --stop-file "$RUN_STOP" \
    >"$RUN_OUT" 2>"$RUN_ERR" 3>&- &
  RUN_PID=$!
}

# wait_for <description> <seconds> <command...> — poll a command every 0.1 s
# until it succeeds; returns 1 on the deadline.
wait_for() {
  local what="$1" limit="$2" i
  shift 2
  for ((i = 0; i < limit * 10; i++)); do
    if "$@" >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.1
  done
  echo "  (gave up waiting for $what after ${limit}s)"
  return 1
}

# count_records <python filter over r> — the records of RUN_OUT the filter
# keeps.
count_records() {
  python3 -I -c '
import json, sys
n = 0
for line in open(sys.argv[1]):
    if line.startswith("{"):
        r = json.loads(line)
        if eval(sys.argv[2]):
            n += 1
print(n)
' "$RUN_OUT" "$1"
}

# at_least <n> <python filter over r> — RUN_OUT holds n records the filter
# keeps.
at_least() {
  [ "$(count_records "$2")" -ge "$1" ]
}

# finish_run — create the stop file and wait up to 30 s for the run to end;
# RUN_RC holds its exit status.
finish_run() {
  local i
  touch "$RUN_STOP"
  for ((i = 0; i < 300; i++)); do
    kill -0 "$RUN_PID" 2>/dev/null || break
    sleep 0.1
  done
  if kill -0 "$RUN_PID" 2>/dev/null; then
    kill "$RUN_PID" 2>/dev/null
    echo "  (run did not end within 30s)"
  fi
  RUN_RC=0
  wait "$RUN_PID" || RUN_RC=$?
  RUN_PID=""
}

# write_log <file> <line...> — a hand-written log for evaluate.
write_log() {
  local file="$1"
  shift
  printf '%s\n' "$@" >"$file"
}

ok_record() { # <stream> <op> <code>
  printf '{"t": 1.0, "s": "%s", "op": "%s", "ok": true, "code": %s, "ms": 5, "msg": ""}' "$1" "$2" "$3"
}

# ---------------------------------------------------------------------------
# run
# ---------------------------------------------------------------------------

@test "run against a Keystone that answers reaches READY on three streams and ends with DONE" {
  start_stub
  start_run "$KEYSTONE"
  wait_for "three READY lines" 30 bash -c \
    "grep -qx 'READY password' '$RUN_OUT' && grep -qx 'READY appcred' '$RUN_OUT' && grep -qx 'READY validate' '$RUN_OUT'"
  wait_for "two validate records" 30 at_least 2 'r["op"] == "validate"'
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  local s
  for s in password appcred validate; do
    soft assert_eq "one READY line for $s" "1" "$(grep -cx "READY $s" "$RUN_OUT")"
  done
  soft assert_eq "one issue record" "1" "$(count_records 'r["op"] == "issue"')"
  soft assert_eq "the issue is the validate stream's first record" "issue" \
    "$(python3 -I -c '
import json, sys
for line in open(sys.argv[1]):
    if line.startswith("{"):
        r = json.loads(line)
        if r["s"] == "validate":
            print(r["op"])
            break
' "$RUN_OUT")"
  soft assert_eq "no failed record" "0" "$(count_records 'not r["ok"]')"
  soft assert_eq "password logins answered 201" "0" \
    "$(count_records 'r["s"] == "password" and (r["op"], r["code"]) != ("login", 201)')"
  soft assert_eq "appcred logins answered 201" "0" \
    "$(count_records 'r["s"] == "appcred" and (r["op"], r["code"]) != ("login", 201)')"
  soft assert_eq "validations answered 200" "0" \
    "$(count_records 'r["op"] == "validate" and r["code"] != 200')"
  soft assert_eq "every record has the seven keys" "0" \
    "$(count_records 'sorted(r) != sorted(["t", "s", "op", "ok", "code", "ms", "msg"])')"
  soft assert_eq "DONE is the last line" "DONE" "$(tail -n 1 "$RUN_OUT")"
  soft assert_eq "one token validated throughout" "1" \
    "$(awk '$1 == "GET" { print $3 }' "$TMP_DIR/requests.log" | sort -u | wc -l | tr -d ' ')"
  soft assert_eq "nothing on stderr" "" "$(cat "$RUN_ERR")"
}

@test "a 401 to the application credential is a record and the other streams go on" {
  start_stub STUB_APPCRED_STATUS=401
  start_run "$KEYSTONE"
  wait_for "two failed appcred records" 30 at_least 2 'r["s"] == "appcred" and not r["ok"]'
  wait_for "two ok password records" 30 at_least 2 'r["s"] == "password" and r["ok"]'
  wait_for "two ok validate records" 30 at_least 2 'r["op"] == "validate" and r["ok"]'
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  soft assert_eq "every appcred record failed with 401" "0" \
    "$(count_records 'r["s"] == "appcred" and (r["ok"], r["code"]) != (False, 401)')"
  soft assert_eq "no READY on appcred" "0" "$(grep -cx 'READY appcred' "$RUN_OUT" || true)"
  soft assert_eq "READY on password" "1" "$(grep -cx 'READY password' "$RUN_OUT")"
  soft assert_eq "READY on validate" "1" "$(grep -cx 'READY validate' "$RUN_OUT")"
  soft assert_eq "the password stream failed nothing" "0" \
    "$(count_records 'r["s"] != "appcred" and not r["ok"]')"
  soft assert_eq "DONE is the last line" "DONE" "$(tail -n 1 "$RUN_OUT")"
}

@test "a closed port is a record with code null and no exit before the stop file" {
  start_run "http://127.0.0.1:$(closed_port)/v3"
  wait_for "two failed records per stream" 30 bash -c '
    for s in password appcred validate; do
      [ "$(grep -c "\"s\": \"$s\", .*\"ok\": false, \"code\": null" "$0")" -ge 2 ] || exit 1
    done' "$RUN_OUT"

  run kill -0 "$RUN_PID"
  assert_eq "the run is still going" "0" "$status"
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  soft assert_eq "no ok record" "0" "$(count_records 'r["ok"]')"
  soft assert_eq "every record has code null" "0" "$(count_records 'r["code"] is not None')"
  soft assert_eq "the validate stream keeps trying to issue" "0" \
    "$(count_records 'r["s"] == "validate" and r["op"] != "issue"')"
  soft assert_eq "no READY line" "0" "$(grep -c '^READY' "$RUN_OUT" || true)"
  soft assert_eq "DONE is the last line" "DONE" "$(tail -n 1 "$RUN_OUT")"
}

@test "an exception other than a failed request ends the run with exit 1, its traceback and no DONE" {
  # urllib refuses a URL without a scheme with ValueError, which is no
  # failed request. No stop file is created: the run has to end on its own.
  start_run "not-a-url"
  wait_for "the run to end on its own" 30 bash -c '! kill -0 "$1" 2>/dev/null' _ "$RUN_PID"
  RUN_RC=0
  wait "$RUN_PID" || RUN_RC=$?
  RUN_PID=""

  assert_eq "run exits 1" "1" "$RUN_RC"
  soft assert_contains "the traceback" "$(cat "$RUN_ERR")" "Traceback"
  soft assert_contains "the exception" "$(cat "$RUN_ERR")" "ValueError"
  soft assert_eq "no record" "0" "$(count_records 'True')"
  soft assert_eq "no DONE" "0" "$(grep -cx DONE "$RUN_OUT" || true)"
}

@test "run without LOAD_PASSWORD or LOAD_APP_CREDENTIAL_SECRET exits 2 before any request" {
  start_stub

  run env -u LOAD_PASSWORD LOAD_APP_CREDENTIAL_SECRET="$SECRET" python3 -I "$LOAD_PY" run \
    --keystone "$KEYSTONE" --user u --user-domain d --project p --project-domain d \
    --app-credential a --stop-file "$TMP_DIR/never"
  soft assert_eq "no password: exit 2" "2" "$status"
  soft assert_contains "no password: names the variable" "$output" "usage: LOAD_PASSWORD is not set"

  run env -u LOAD_APP_CREDENTIAL_SECRET LOAD_PASSWORD="$PASSWORD" python3 -I "$LOAD_PY" run \
    --keystone "$KEYSTONE" --user u --user-domain d --project p --project-domain d \
    --app-credential a --stop-file "$TMP_DIR/never"
  soft assert_eq "no secret: exit 2" "2" "$status"
  soft assert_contains "no secret: names the variable" "$output" "usage: LOAD_APP_CREDENTIAL_SECRET is not set"

  soft assert_file_not_exists "$TMP_DIR/requests.log"
}

@test "no line of a run holds the password, the secret or an issued token" {
  # The 401 body echoes the secret it got, so the run has to keep it out.
  start_stub STUB_APPCRED_STATUS=401
  start_run "$KEYSTONE"
  wait_for "two validate records" 30 at_least 2 'r["op"] == "validate"'
  wait_for "two failed appcred records" 30 at_least 2 'r["s"] == "appcred" and not r["ok"]'
  finish_run

  assert_eq "run exits 0" "0" "$RUN_RC"
  local output_all token
  output_all="$(cat "$RUN_OUT" "$RUN_ERR")"
  soft assert_not_contains "no password" "$output_all" "$PASSWORD"
  soft assert_not_contains "no secret" "$output_all" "$SECRET"
  soft assert_contains "the redacted echo" "$output_all" 'no login with ***'
  while read -r token; do
    soft assert_not_contains "no token $token" "$output_all" "$token"
  done <"$TMP_DIR/tokens.log"
}

# ---------------------------------------------------------------------------
# evaluate
# ---------------------------------------------------------------------------

@test "evaluate passes a log with ok records of three streams and DONE" {
  write_log "$TMP_DIR/load.log" "READY password" \
    "$(ok_record password login 201)" "$(ok_record appcred login 201)" \
    "$(ok_record validate issue 201)" "$(ok_record validate validate 200)" \
    "$(ok_record password login 201)" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --summary "$TMP_DIR/load.tsv"
  assert_eq "exit status" "0" "$status"
  assert_eq "the stream lines" "stream password: 2 ok, 0 failed
stream appcred: 1 ok, 0 failed
stream validate: 2 ok, 0 failed" "$output"
  assert_eq "the summary" "password	2	0
appcred	1	0
validate	2	0" "$(cat "$TMP_DIR/load.tsv")"
}

@test "evaluate fails a log with one failed validate record" {
  local bad='{"t": 2.0, "s": "validate", "op": "validate", "ok": false, "code": 404, "ms": 3, "msg": "HTTP 404"}'
  write_log "$TMP_DIR/load.log" "$(ok_record password login 201)" "$(ok_record appcred login 201)" \
    "$(ok_record validate issue 201)" "$(ok_record validate validate 200)" "$bad" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log" --summary "$TMP_DIR/load.tsv"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the stream line" "$output" "stream validate: 2 ok, 1 failed"
  soft assert_contains "the FAIL line" "$output" "FAIL: stream validate: 1 failed record(s)"
  soft assert_eq "one FAIL line" "1" "$(grep -c '^FAIL:' <<<"$output")"
  soft assert_eq "one offending line" "offending: $bad" "$(grep '^offending:' <<<"$output")"
  soft assert_contains "the summary row" "$(cat "$TMP_DIR/load.tsv")" "validate	2	1"
}

@test "evaluate fails a log without an appcred record" {
  write_log "$TMP_DIR/load.log" "$(ok_record password login 201)" \
    "$(ok_record validate issue 201)" "$(ok_record validate validate 200)" "DONE"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the FAIL line" "$output" "FAIL: stream appcred: no record"
  soft assert_contains "the stream line" "$output" "stream appcred: 0 ok, 0 failed"
}

@test "evaluate fails a log without DONE" {
  write_log "$TMP_DIR/load.log" "$(ok_record password login 201)" "$(ok_record appcred login 201)" \
    "$(ok_record validate issue 201)" "$(ok_record validate validate 200)"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/load.log"
  assert_eq "exit status" "1" "$status"
  soft assert_contains "the FAIL line" "$output" "FAIL: the load printed no DONE"
  soft assert_eq "one FAIL line" "1" "$(grep -c '^FAIL:' <<<"$output")"
}

@test "evaluate exits 2 on an empty log, a missing log and a line that is no record" {
  : >"$TMP_DIR/empty.log"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/empty.log"
  soft assert_eq "empty: exit 2" "2" "$status"
  soft assert_eq "empty: message" "evaluate: log $TMP_DIR/empty.log is empty" "$output"

  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/missing.log"
  soft assert_eq "missing: exit 2" "2" "$status"
  soft assert_contains "missing: message" "$output" "evaluate: cannot read log $TMP_DIR/missing.log: "

  write_log "$TMP_DIR/bad.log" "$(ok_record password login 201)" '{"s": "password"}' "DONE"
  run python3 -I "$LOAD_PY" evaluate --log "$TMP_DIR/bad.log" --summary "$TMP_DIR/bad.tsv"
  soft assert_eq "no record: exit 2" "2" "$status"
  soft assert_eq "no record: message" "evaluate: line 2 of $TMP_DIR/bad.log is not a load record" "$output"
  soft assert_file_not_exists "$TMP_DIR/bad.tsv"
}
