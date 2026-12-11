#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Continuous load of the brownfield Kolla leg (#1951).

``run`` puts load on the Keystone that clients use while the ControlPlane
adopts it. The pod of 01-load-pod.yaml starts it on the Tempest image, so it
uses the standard library only and keeps to Python 3.10 syntax. It runs three
streams, one thread each, one request per second with a 15 s timeout, until
the stop file exists:

  password  POST /auth/tokens with the user's password, scoped to the
            project (op login); ok on 201 with X-Subject-Token.
  appcred   POST /auth/tokens with the application credential by name, with
            the user and its domain (op login); ok on 201 with
            X-Subject-Token.
  validate  GET /auth/tokens with one token as X-Auth-Token and
            X-Subject-Token (op validate); ok on 200. Before its first cycle
            the stream issues that token with the password (op issue), and
            it validates the same token for the rest of the run.

Each request writes one JSON line {"t", "s", "op", "ok", "code", "ms", "msg"}
to stdout, the record format of tests/e2e-chaos/lib/workload.py. A stream
prints ``READY <stream>`` after its first ok login or validate record, and
``run`` prints ``DONE`` once the stop file exists and every stream ended. No
token, password or secret is ever printed. A request that fails is a record,
never an exit; an exception of any other class ends the run with its
traceback and exit 1. The password comes from LOAD_PASSWORD and the
application credential's secret from LOAD_APP_CREDENTIAL_SECRET; without
either ``run`` exits 2 before any request.

``evaluate`` runs on the CI runner. It reads the log of a ``run``, prints
``stream <s>: <ok> ok, <failed> failed`` per stream and writes the same as
``<stream><TAB><ok><TAB><failed>`` rows to the summary file. It exits 0 when
each stream has at least one ok record, no record failed and the log holds
DONE, 1 with one ``FAIL:`` line per violation, and 2 on an input error.

docs/reference/testing/brownfield-kolla-e2e-tests.md describes both.
"""

from __future__ import annotations

import argparse
import http.client
import json
import os
import sys
import threading
import time
import traceback
import urllib.error
import urllib.request
from typing import Any, Callable

HTTP_TIMEOUT = 15
CYCLE_SECONDS = 1
STOP_POLL = 0.5
MSG_LIMIT = 200
OFFENDING_LIMIT = 10
STREAMS = ("password", "appcred", "validate")

# HTTPError, URLError and socket.timeout are all OSErrors. http.client raises
# its own HTTPException family (IncompleteRead, BadStatusLine) when a server
# goes away in the middle of an answer.
TRANSPORT_ERRORS = (OSError, http.client.HTTPException)


class OpFailed(Exception):
    """A request that got an answer, but not the one it needs."""

    def __init__(self, msg: str, code: int | None) -> None:
        """Keep the HTTP status of the answer."""
        super().__init__(msg)
        self.code = code


class Recorder:
    """Write records and plain lines to stdout, one whole line at a time."""

    def __init__(self, secrets: list[str]) -> None:
        """Remember the values no line may carry."""
        self._lock = threading.Lock()
        self._secrets = [s for s in secrets if s]

    def hide(self, value: str) -> None:
        """Add a value, such as an issued token, that no line may carry."""
        if value:
            with self._lock:
                self._secrets.append(value)

    def line(self, text: str) -> None:
        """Print one plain line such as READY or DONE."""
        with self._lock:
            sys.stdout.write(text + "\n")
            sys.stdout.flush()

    def record(self, start: float, stream: str, op: str, ok: bool,
               code: int | None, msg: str = "") -> None:
        """Print the JSON record of one request that began at start."""
        if msg:
            with self._lock:
                for secret in self._secrets:
                    msg = msg.replace(secret, "***")
        self.line(json.dumps({
            "t": round(start, 3),
            "s": stream,
            "op": op,
            "ok": ok,
            "code": code,
            "ms": int((time.time() - start) * 1000),
            "msg": msg[:MSG_LIMIT],
        }))


def http_detail(exc: urllib.error.HTTPError) -> str:
    """Describe an HTTP error by its status and the start of its body."""
    try:
        body = exc.read(MSG_LIMIT).decode("utf-8", "replace")
    except TRANSPORT_ERRORS:
        body = ""
    finally:
        exc.close()
    return f"HTTP {exc.code} {exc.reason}: {body}".strip()


class Load:
    """The three streams against one Keystone, and the stop they share."""

    def __init__(self, args: argparse.Namespace, password: str,
                 secret: str) -> None:
        """Keep the options and the two secrets of the run."""
        self.keystone = args.keystone.rstrip("/")
        self.args = args
        self.password = password
        self.secret = secret
        self.rec = Recorder([password, secret])
        self.stop = threading.Event()
        # Keystone on the VIP never goes through a proxy.
        self.opener = urllib.request.build_opener(
            urllib.request.ProxyHandler({}))

    def request(self, method: str, path: str, body: dict | None,
                headers: dict[str, str]) -> tuple[int, Any]:
        """Send one request and return its status and its headers."""
        data = None
        all_headers = {"Accept": "application/json", **headers}
        if body is not None:
            data = json.dumps(body).encode()
            all_headers["Content-Type"] = "application/json"
        req = urllib.request.Request(self.keystone + path, data=data,
                                     method=method, headers=all_headers)
        with self.opener.open(req, timeout=HTTP_TIMEOUT) as resp:
            resp.read()
            return resp.status, resp.headers

    def password_body(self) -> dict:
        """Build the project-scoped password login of the user."""
        a = self.args
        return {"auth": {
            "identity": {"methods": ["password"], "password": {"user": {
                "name": a.user, "domain": {"name": a.user_domain},
                "password": self.password}}},
            "scope": {"project": {"name": a.project,
                                  "domain": {"name": a.project_domain}}},
        }}

    def appcred_body(self) -> dict:
        """Build the application credential login by name."""
        a = self.args
        return {"auth": {"identity": {
            "methods": ["application_credential"],
            "application_credential": {
                "name": a.app_credential, "secret": self.secret,
                "user": {"name": a.user,
                         "domain": {"name": a.user_domain}}}}}}

    def login(self, body: dict) -> tuple[int, str]:
        """POST a login and return status and token, or fail the request."""
        status, headers = self.request("POST", "/auth/tokens", body, {})
        token = headers.get("X-Subject-Token", "")
        if status != 201 or not token:
            raise OpFailed(f"answer {status} carries no X-Subject-Token",
                           status)
        self.rec.hide(token)
        return status, token

    def attempt(self, stream: str, op: str,
                call: Callable[[], tuple[int, Any]]) -> tuple[bool, Any]:
        """Run one request, write its record and return (ok, result)."""
        start = time.time()
        try:
            result = call()
        except urllib.error.HTTPError as exc:
            self.rec.record(start, stream, op, False, exc.code,
                            http_detail(exc))
            return False, None
        except OpFailed as exc:
            self.rec.record(start, stream, op, False, exc.code, str(exc))
            return False, None
        except TRANSPORT_ERRORS as exc:
            self.rec.record(start, stream, op, False, None, repr(exc))
            return False, None
        self.rec.record(start, stream, op, True, result[0])
        return True, result[1]

    def pause(self, start: float) -> None:
        """Wait out the rest of the cycle that began at start."""
        self.stop.wait(max(0.0, CYCLE_SECONDS - (time.time() - start)))

    def loop(self, stream: str) -> None:
        """Run one stream until the stop."""
        ready = False
        token = ""
        while not self.stop.is_set():
            start = time.time()
            if stream == "password":
                ok, _ = self.attempt(stream, "login",
                                     lambda: self.login(self.password_body()))
            elif stream == "appcred":
                ok, _ = self.attempt(stream, "login",
                                     lambda: self.login(self.appcred_body()))
            else:
                if not token:
                    # The one token the stream validates, issued before its
                    # first validation; a failed issue is tried again on the
                    # next cycle.
                    _, issued = self.attempt(
                        stream, "issue",
                        lambda: self.login(self.password_body()))
                    token = issued or ""
                ok = False
                if token:
                    ok, _ = self.attempt(stream, "validate",
                                         lambda: self.validate(token))
            if ok and not ready:
                ready = True
                self.rec.line(f"READY {stream}")
            self.pause(start)

    def validate(self, token: str) -> tuple[int, None]:
        """Validate the token with itself, or fail the request."""
        status, _ = self.request("GET", "/auth/tokens", None, {
            "X-Auth-Token": token, "X-Subject-Token": token})
        if status != 200:
            raise OpFailed(f"answer {status}, not 200", status)
        return status, None


def usage(reason: str) -> None:
    """Print a usage error and exit 2."""
    print(f"usage: {reason}", file=sys.stderr)
    sys.exit(2)


def cmd_run(args: argparse.Namespace) -> int:
    """Run the three streams until the stop file exists."""
    password = os.environ.get("LOAD_PASSWORD", "")
    if not password:
        usage("LOAD_PASSWORD is not set")
    secret = os.environ.get("LOAD_APP_CREDENTIAL_SECRET", "")
    if not secret:
        usage("LOAD_APP_CREDENTIAL_SECRET is not set")

    load = Load(args, password, secret)
    crashes: list[Any] = []

    def guard(stream: str) -> None:
        # Anything but a request failure is a defect of the load: it ends the
        # run with the traceback instead of a stream that quietly stops.
        try:
            load.loop(stream)
        except Exception:
            crashes.append(sys.exc_info())
            load.stop.set()

    threads = [threading.Thread(target=guard, args=(s,), name=s, daemon=True)
               for s in STREAMS]
    for thread in threads:
        thread.start()
    while not load.stop.is_set() and not os.path.exists(args.stop_file):
        time.sleep(STOP_POLL)
    load.stop.set()
    for thread in threads:
        thread.join()
    if crashes:
        traceback.print_exception(*crashes[0])
        return 1
    load.rec.line("DONE")
    return 0


def input_error(reason: str) -> None:
    """Print the reason evaluate cannot judge its input and exit 2."""
    print(f"evaluate: {reason}", file=sys.stderr)
    sys.exit(2)


def is_record(value: Any) -> bool:
    """Whether a parsed line is a record of one of the three streams."""
    return (isinstance(value, dict) and value.get("s") in STREAMS
            and isinstance(value.get("op"), str)
            and isinstance(value.get("ok"), bool))


def cmd_evaluate(args: argparse.Namespace) -> int:
    """Judge the log of a run and write its summary."""
    try:
        with open(args.log, encoding="utf-8", errors="replace") as fh:
            lines = fh.read().splitlines()
    except OSError as exc:
        input_error(f"cannot read log {args.log}: {exc}")
    if not any(line.strip() for line in lines):
        input_error(f"log {args.log} is empty")

    counts = {s: [0, 0] for s in STREAMS}
    offending: list[str] = []
    done = False
    for number, line in enumerate(lines, start=1):
        text = line.strip()
        if text == "DONE":
            done = True
        if not text.startswith("{"):
            continue
        try:
            rec = json.loads(text)
        except ValueError:
            rec = None
        if not is_record(rec):
            input_error(f"line {number} of {args.log} is not a load record")
        if rec["ok"]:
            counts[rec["s"]][0] += 1
        else:
            counts[rec["s"]][1] += 1
            offending.append(text)

    fails = []
    for s in STREAMS:
        ok, failed = counts[s]
        print(f"stream {s}: {ok} ok, {failed} failed")
        if ok + failed == 0:
            fails.append(f"stream {s}: no record")
        elif failed:
            fails.append(f"stream {s}: {failed} failed record(s)")
    if not done:
        fails.append("the load printed no DONE")
    if args.summary:
        with open(args.summary, "w", encoding="utf-8") as fh:
            for s in STREAMS:
                fh.write(f"{s}\t{counts[s][0]}\t{counts[s][1]}\n")
    for fail in fails:
        print(f"FAIL: {fail}")
    if fails:
        for text in offending[:OFFENDING_LIMIT]:
            print(f"offending: {text}")
        return 1
    return 0


def parse(argv: list[str]) -> argparse.Namespace:
    """Parse the command line of run and evaluate."""
    parser = argparse.ArgumentParser(prog="load.py")
    sub = parser.add_subparsers(dest="command", required=True)
    run = sub.add_parser("run", help="put load on Keystone until the stop")
    run.add_argument("--keystone", required=True,
                     help="identity root, http://<vip>:5000/v3")
    run.add_argument("--user", required=True)
    run.add_argument("--user-domain", required=True)
    run.add_argument("--project", required=True)
    run.add_argument("--project-domain", required=True)
    run.add_argument("--app-credential", required=True,
                     help="name of the user's application credential")
    run.add_argument("--stop-file", required=True)
    run.set_defaults(func=cmd_run)
    ev = sub.add_parser("evaluate", help="judge the log of a run")
    ev.add_argument("--log", required=True)
    ev.add_argument("--summary", default="")
    ev.set_defaults(func=cmd_evaluate)
    return parser.parse_args(argv)


def main(argv: list[str]) -> int:
    """Dispatch to run or evaluate."""
    args = parse(argv)
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
