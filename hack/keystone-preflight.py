#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Map an existing Keystone to the fields of a CobaltCore OpenStack ControlPlane.

The preflight of a Keystone takeover reads a Keystone that CobaltCore
OpenStack does not run and changes nothing.

``collect`` runs on a host of the existing installation and needs nothing but
this file. It runs read-only commands in the running Keystone container
through the command prefix of --exec, for example ``docker exec -i keystone``:
it reads /etc/keystone/keystone.conf, the Keystone version, the rows of the
alembic_version table, the file names of the Fernet and credential key
repositories, the policy file and the domain configuration files. Unless
--skip-api is set, it reads the catalog, the domains, the admin identity and
the federation objects from the identity API with the OS_* variables of an
admin-openrc.sh. It redacts passwords and secrets, then writes the bundle
directory --out.

Exit codes: 0 success; 1 a judged failure (collect: a read of the existing
installation failed); 2 an input error. No password, token or key content is
printed or written. Only the standard library is used, in the syntax of
Python 3.9.
"""

from __future__ import annotations

import argparse
import http.client
import json
import os
import posixpath
import re
import shlex
import shutil
import socket
import ssl
import subprocess
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from typing import Any

EXIT_OK = 0
EXIT_JUDGED = 1
EXIT_INPUT = 2

CONF_DIR = "/etc/keystone"
CONF_PATH = CONF_DIR + "/keystone.conf"
FERNET_REPOSITORY = CONF_DIR + "/fernet-keys"
CREDENTIAL_REPOSITORY = CONF_DIR + "/credential-keys"
DOMAIN_CONFIG_DIR = CONF_DIR + "/domains"
POLICY_FILES = ("policy.yaml", "policy.json")
DOMAIN_FILE = re.compile(r"^keystone\.([^/]+)\.conf$")
VERSION = re.compile(r"\d+\.\d+\.\d+")
COMMAND_TIMEOUT = 120
API_TIMEOUT = 30
NO_SUCH_FILE = "No such file or directory"

REDACTED = "<redacted>"
REDACT_NAMES = ("password", "admin_token", "hmac_keys", "memcache_secret_key")
REDACT_SUFFIXES = ("_password", "_secret", "_passphrase", "_key")
# user:password@ of a URL, also after the comma (and the line break) of a
# multi-host transport_url. The password runs to the first @, as SQLAlchemy
# reads it, and on to the last @ before the next host, path or query, as
# oslo.messaging reads it.
URL_CREDENTIALS = re.compile(r"(?:(?<=://)|(?<=,))(\s*)([^:@,/\s]*):([^@\n]*@(?:[^@\n,/?#]*@)*)")
# The Apache directives whose arguments are secrets: every directive whose
# name ends in Secret, Passphrase, Password, SharedKeys or BearerToken, which
# covers mod_auth_openidc's OIDCClientSecret, OIDCCryptoPassphrase,
# OIDCOAuthVerifySharedKeys and OIDCOAuthIntrospectionClientAuthBearerToken,
# and the two mod_auth_openidc directives whose arguments can hold a
# username:password or a symmetric key.
HTTPD_SECRETS = ("oidcoutgoingproxy", "oidcprovidersignedjwksuri")
HTTPD_SECRET_SUFFIXES = ("secret", "passphrase", "password", "sharedkeys", "bearertoken")
# A single backslash at the end of an Apache line. Apache drops it with the
# line break and reads on into the next line, which can split a name.
HTTPD_CONTINUATION = re.compile(r"(?<!\\)\\\r?$")
# The first word of an Apache line, which Apache reads as the directive name:
# a string in double or single quotes, or a run of non-blanks.
HTTPD_WORD = re.compile(r"""\s*(?:"([^"]*)"|'([^']*)'|(\S+))""")

# Runs in the Keystone container with the interpreter of keystone-manage. It
# prints the version_num rows as a JSON list, or one ERROR line without the
# database URL and its password.
SCHEMA_PROGRAM = r'''
import configparser
import json
import re
import sys
import urllib.parse

CONF = "/etc/keystone/keystone.conf"


def main():
    url = ""
    try:
        parser = configparser.RawConfigParser(strict=False, empty_lines_in_values=False)
        parser.read(CONF)
        url = parser.get("database", "connection").strip()
        if len(url) > 1 and url[0] == url[-1] and url[0] in "\"'":
            url = url[1:-1]
        import sqlalchemy
        engine = sqlalchemy.create_engine(url)
        with engine.connect() as conn:
            rows = conn.execute(sqlalchemy.text("SELECT version_num FROM alembic_version")).fetchall()
        print(json.dumps(sorted(str(row[0]) for row in rows)))
    except Exception as exc:
        lines = str(exc).splitlines()
        message = lines[0] if lines else ""
        if url:
            message = message.replace(url, "<url>")
            match = re.search(r"://[^:/@]*:([^@]*)@", url)
            if match and match.group(1):
                for secret in (match.group(1), urllib.parse.unquote(match.group(1))):
                    message = message.replace(secret, "<redacted>")
        print("ERROR: %s: %s" % (type(exc).__name__, message))
        sys.exit(1)


main()
'''


class InputError(Exception):
    """An input the subcommand cannot use; main exits 2 with the reason."""


class ReadError(Exception):
    """A failed read of the existing installation; main exits 1 with the reason."""


# ---------------------------------------------------------------------------
# INI files
# ---------------------------------------------------------------------------


@dataclass
class Entry:
    """One option of an INI file and the lines (0-based) it spans."""

    section: str
    key: str
    value: str
    first: int
    last: int


def split_assignment(line: str) -> tuple[str, str] | None:
    """Return key and value of an oslo.config assignment, or None.

    The first ``=`` or ``:`` splits the line, as in oslo.config's iniparser,
    and one pair of matching quotes around the value is removed.
    """
    colon = line.find(":")
    equal = line.find("=")
    if colon < 0 and equal < 0:
        return None
    cut = equal if colon < 0 or 0 <= equal < colon else colon
    key, value = line[:cut].strip(), line[cut + 1:].strip()
    if value and value[0] == value[-1] and value[0] in "\"'":
        value = value[1:-1]
    if not key:
        return None
    return key, value


def parse_ini(text: str, name: str, error: type) -> list[Entry]:
    """Return the options of an INI file in the order of the file.

    The reader follows oslo.config: a line led by whitespace continues the
    value before it (joined with a newline), a blank line or a comment ends a
    value, and lines starting with ``#`` or ``;`` are comments. Every value of
    a repeated key is kept. A line that fits none of these raises error, with
    the line number and without the line, which could hold a secret.
    """
    entries: list[Entry] = []
    section = None
    current = None
    for number, raw in enumerate(text.split("\n")):
        line = raw.rstrip()
        where = f"{name} line {number + 1}"
        if not line:
            current = None
            continue
        if line[0] in " \t":
            if current is not None:
                current.value += "\n" + line.lstrip()
                current.last = number
                continue
            if line.lstrip().startswith(("#", ";")):
                continue
            raise error(f"{where}: a continuation line without an option")
        current = None
        if line.startswith(("#", ";")):
            continue
        if line.startswith("["):
            if not line.endswith("]") or len(line) <= 2:
                raise error(f"{where}: a section header without a name or a closing bracket")
            section = line[1:-1]
            continue
        if section is None:
            raise error(f"{where}: an option before the first section")
        assignment = split_assignment(line)
        if assignment is None:
            raise error(f"{where}: neither an option, a section nor a comment")
        current = Entry(section, assignment[0], assignment[1], number, number)
        entries.append(current)
    return entries


def ini_values(entries: list[Entry]) -> dict[tuple[str, str], list[str]]:
    """Return every value of each (section, key), keys in file order."""
    values: dict[tuple[str, str], list[str]] = {}
    for entry in entries:
        values.setdefault((entry.section, entry.key), []).append(entry.value)
    return values


def last(values: dict[tuple[str, str], list[str]], section: str, key: str) -> str | None:
    """Return the value oslo.config reads for a key, the last one, or None."""
    found = values.get((section, key))
    return found[-1] if found else None


# ---------------------------------------------------------------------------
# Redaction
# ---------------------------------------------------------------------------


def secret_name(name: str) -> bool:
    """Return whether an option name, or a backend argument name, names a secret."""
    name = name.lower()
    return name in REDACT_NAMES or name.endswith(REDACT_SUFFIXES)


def redact_value(key: str, value: str) -> str:
    """Return the value with its secrets replaced by <redacted>.

    The whole value goes for a secret option name. For [cache]
    backend_argument, which oslo.cache reads as ``<argname>:<value>``, the
    value of a secret argname goes and the argname stays. Otherwise the
    password of every user:password@ pair of a URL goes and the user stays.
    """
    if value and secret_name(key):
        return REDACTED
    argument, colon, rest = value.partition(":")
    if key.lower() == "backend_argument" and colon and rest and secret_name(argument.strip()):
        return f"{argument}:{REDACTED}"
    return URL_CREDENTIALS.sub(lambda match: f"{match.group(1)}{match.group(2)}:{REDACTED}@", value)


def redact_ini(text: str, file: str, name: str) -> tuple[str, list[dict]]:
    """Return the INI text with its secrets redacted and the redactions.

    An option with a redacted value is rewritten as ``key = value``; every
    other line stays as it was. Each redaction is a dict of file, section and
    key, listed once.
    """
    lines = text.split("\n")
    redactions: list[dict] = []
    for entry in reversed(parse_ini(text, name, ReadError)):
        new = redact_value(entry.key, entry.value)
        if new == entry.value:
            continue
        parts = new.split("\n")
        lines[entry.first:entry.last + 1] = (
            [f"{entry.key} = {parts[0]}"] + ["    " + part for part in parts[1:]])
        record = {"file": file, "section": entry.section, "key": entry.key}
        if record not in redactions:
            redactions.insert(0, record)
    return "\n".join(lines), redactions


def httpd_secret(line: str) -> str:
    """Return the first word of an Apache line when it names a secret directive, else ""."""
    match = HTTPD_WORD.match(line)
    name = (match.group(1) or match.group(2) or match.group(3) or "") if match else ""
    lower = name.lower()
    return name if lower in HTTPD_SECRETS or lower.endswith(HTTPD_SECRET_SUFFIXES) else ""


def redact_httpd(text: str, file: str) -> tuple[str, list[dict]]:
    """Return an Apache file with the arguments of its secret directives redacted.

    The lines that continuation backslashes join are read as one line, as
    Apache reads them. That line becomes ``<name> <redacted>`` when its first
    word, or the first word of one of the lines it joins, is a secret
    directive.
    """
    physical = text.split("\n")
    lines: list[str] = []
    redactions: list[dict] = []
    first = 0
    while first < len(physical):
        last = first
        while HTTPD_CONTINUATION.search(physical[last]) and last + 1 < len(physical):
            last += 1
        span = physical[first:last + 1]
        first = last + 1
        joined = "".join(HTTPD_CONTINUATION.sub("", line) for line in span[:-1]) + span[-1]
        name = next(filter(None, map(httpd_secret, [joined] + span)), "")
        if not name:
            lines.extend(span)
            continue
        lines.append(f"{joined[:len(joined) - len(joined.lstrip())]}{name} {REDACTED}")
        record = {"file": file, "section": None, "key": name}
        if record not in redactions:
            redactions.append(record)
    return "\n".join(lines), redactions


# ---------------------------------------------------------------------------
# collect: the container
# ---------------------------------------------------------------------------


class Container:
    """Runs commands in the Keystone container through the --exec prefix."""

    def __init__(self, prefix: str):
        try:
            self.prefix = shlex.split(prefix)
        except ValueError as exc:
            raise InputError(f"--exec cannot be split: {exc}") from exc
        if not self.prefix:
            raise InputError("--exec is empty")

    def call(self, argv: list[str], stdin: bytes = b"") -> subprocess.CompletedProcess:
        """Run argv after the prefix, without a shell, and return the result.

        stdin is always passed, empty by default, so an ``exec -i`` prefix
        never reads the terminal.
        """
        try:
            return subprocess.run(self.prefix + argv, input=stdin, stdout=subprocess.PIPE,
                                  stderr=subprocess.PIPE, timeout=COMMAND_TIMEOUT, check=False)
        except OSError as exc:
            raise InputError(f"cannot run {self.prefix[0]}: {exc.strerror}") from exc
        except subprocess.TimeoutExpired as exc:
            raise ReadError(f"{shlex.join(argv)}: no answer within {COMMAND_TIMEOUT} s") from exc

    def read(self, argv: list[str], optional: bool = False) -> str | None:
        """Return the stdout of argv.

        With optional, a command that fails with "No such file or directory"
        returns None. Any other failure raises ReadError with the first line
        of stderr.
        """
        done = self.call(argv)
        stderr = done.stderr.decode("utf-8", errors="replace")
        if done.returncode != 0:
            if optional and NO_SUCH_FILE in stderr:
                return None
            lines = stderr.strip().splitlines()
            raise ReadError(f"{shlex.join(argv)} exited {done.returncode}: "
                            f"{lines[0] if lines else 'no message'}")
        return done.stdout.decode("utf-8", errors="replace")


def file_names(listing: str | None) -> list[str]:
    """Return the sorted names of an ``ls -1`` listing."""
    return sorted(line.strip() for line in (listing or "").splitlines() if line.strip())


def read_version(container: Container) -> str:
    """Return the version keystone-manage --version prints."""
    done = container.call(["keystone-manage", "--version"])
    text = (done.stdout + b"\n" + done.stderr).decode("utf-8", errors="replace")
    match = VERSION.search(text)
    if done.returncode != 0 or not match:
        raise ReadError(f"keystone-manage --version exited {done.returncode} and printed no version")
    return match.group(0)


def read_interpreter(container: Container) -> list[str]:
    """Return the interpreter of the #! line of keystone-manage."""
    line = (container.read(["sh", "-c", 'head -n 1 "$(command -v keystone-manage)"']) or "").strip()
    try:
        words = shlex.split(line[2:]) if line.startswith("#!") else []
    except ValueError:
        words = []
    if not any(posixpath.basename(word).startswith("python") for word in words):
        raise ReadError(f"keystone-manage is not a Python script: {line or 'its first line is empty'}")
    return words


def read_alembic_versions(container: Container, interpreter: list[str]) -> list[str]:
    """Return the version_num rows of the alembic_version table."""
    argv = interpreter + ["-"]
    done = container.call(argv, SCHEMA_PROGRAM.encode("utf-8"))
    lines = done.stdout.decode("utf-8", errors="replace").splitlines()
    if done.returncode != 0:
        errors = [line for line in lines if line.startswith("ERROR: ")]
        for line in errors:
            print(line, file=sys.stderr)
        stderr = done.stderr.decode("utf-8", errors="replace").strip().splitlines()
        detail = "" if errors else f": {stderr[0] if stderr else 'no message'}"
        raise ReadError(f"the schema program ({shlex.join(argv)}) exited {done.returncode}{detail}")
    try:
        versions = json.loads(lines[-1]) if lines else None
    except ValueError:
        versions = None
    if not isinstance(versions, list) or not all(isinstance(v, str) for v in versions):
        raise ReadError("the schema program printed no result; does the --exec prefix pass stdin (-i)?")
    return versions


# ---------------------------------------------------------------------------
# collect: the identity API
# ---------------------------------------------------------------------------


class IdentityApi:
    """Reads the identity API below the v3 base of OS_AUTH_URL."""

    def __init__(self, auth_url: str, context: ssl.SSLContext | None):
        base = auth_url.rstrip("/")
        if not urllib.parse.urlsplit(base).path.endswith("/v3"):
            base += "/v3"
        self.base = base
        self.context = context
        self.token = ""

    def request(self, method: str, path: str, body: dict | None = None) -> tuple[int, Any, Any]:
        """Return status, JSON body and headers; an HTTP error returns its status."""
        url = self.base + path
        headers = {"Accept": "application/json"}
        data = None
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        if self.token:
            headers["X-Auth-Token"] = self.token
        request = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(request, timeout=API_TIMEOUT, context=self.context) as answer:
                status, raw, answer_headers = answer.status, answer.read(), answer.headers
        except urllib.error.HTTPError as exc:
            exc.close()
            return exc.code, None, None
        except urllib.error.URLError as exc:
            raise ReadError(f"{method} {url}: {exc.reason}") from exc
        except (OSError, http.client.HTTPException) as exc:
            raise ReadError(f"{method} {url}: {exc}") from exc
        try:
            payload = json.loads(raw)
        except ValueError as exc:
            raise ReadError(f"{method} {url}: the answer is not JSON") from exc
        return status, payload, answer_headers

    def login(self, env: dict) -> dict:
        """Take a project-scoped token with the password and return its body."""
        user = env["OS_USERNAME"]
        body = {"auth": {
            "identity": {"methods": ["password"], "password": {"user": {
                "name": user,
                "domain": {"name": env.get("OS_USER_DOMAIN_NAME") or "Default"},
                "password": env["OS_PASSWORD"]}}},
            "scope": {"project": {
                "name": env["OS_PROJECT_NAME"],
                "domain": {"name": env.get("OS_PROJECT_DOMAIN_NAME") or "Default"}}}}}
        url = self.base + "/auth/tokens"
        status, payload, headers = self.request("POST", "/auth/tokens", body)
        if status == 401:
            raise ReadError(f"POST {url}: authentication failed for user {user}")
        if status != 201:
            raise ReadError(f"POST {url}: HTTP {status}")
        self.token = headers.get("X-Subject-Token") or ""
        if not self.token or not isinstance(payload, dict):
            raise ReadError(f"POST {url}: the answer carries no token")
        return payload.get("token") or {}

    def items(self, name: str, path: str, key: str, errors: list[dict]) -> list:
        """Return the list key of GET path.

        HTTP 403 returns an empty list, and a list marked truncated is kept;
        both add an entry to errors. Any other HTTP error raises ReadError.
        """
        status, payload, _ = self.request("GET", path)
        if status == 403:
            errors.append({"list": name, "status": 403})
            return []
        if status != 200:
            raise ReadError(f"GET {self.base}{path}: HTTP {status}")
        found = payload.get(key) if isinstance(payload, dict) else None
        if not isinstance(found, list):
            raise ReadError(f"GET {self.base}{path}: the answer has no list {key}")
        if payload.get("truncated") is True:
            errors.append({"list": name, "truncated": True})
        return found


def names_of(items: list) -> list[str]:
    """Return the sorted names of a list of API objects."""
    return sorted(str(item.get("name", "")) for item in items if isinstance(item, dict))


def read_api(env: dict, context: ssl.SSLContext | None) -> dict:
    """Return the API record; the token is never part of it."""
    api = IdentityApi(env["OS_AUTH_URL"], context)
    token = api.login(env)
    user = token.get("user") or {}
    project = token.get("project") or {}
    user_id = urllib.parse.quote(str(user.get("id", "")), safe="")
    errors: list[dict] = []
    record: dict[str, Any] = {"auth_url": env["OS_AUTH_URL"]}
    record["services"] = api.items("services", "/services", "services", errors)
    record["endpoints"] = api.items("endpoints", "/endpoints", "endpoints", errors)
    record["regions"] = api.items("regions", "/regions", "regions", errors)
    record["domains"] = api.items("domains", "/domains", "domains", errors)
    assignments = api.items("role_assignments", f"/role_assignments?user.id={user_id}&include_names=true",
                            "role_assignments", errors)
    system_roles = api.items("system_roles", f"/system/users/{user_id}/roles", "roles", errors)
    record["admin"] = {
        "user": {"id": user.get("id"), "name": user.get("name"),
                 "domain": (user.get("domain") or {}).get("name")},
        "project": {"id": project.get("id"), "name": project.get("name"),
                    "domain": (project.get("domain") or {}).get("name")},
        "roles": names_of(token.get("roles") or []),
        "system_roles": names_of(system_roles),
        "role_assignments": assignments,
    }
    record["identity_providers"] = api.items(
        "identity_providers", "/OS-FEDERATION/identity_providers", "identity_providers", errors)
    record["mappings"] = api.items("mappings", "/OS-FEDERATION/mappings", "mappings", errors)
    record["protocols"] = {}
    for provider in record["identity_providers"]:
        provider_id = str(provider.get("id", ""))
        record["protocols"][provider_id] = api.items(
            f"protocols/{provider_id}",
            f"/OS-FEDERATION/identity_providers/{urllib.parse.quote(provider_id, safe='')}/protocols",
            "protocols", errors)
    record["errors"] = errors
    return record


# ---------------------------------------------------------------------------
# collect
# ---------------------------------------------------------------------------


def write_text(path: str, text: str) -> None:
    """Write text to path."""
    with open(path, "w", encoding="utf-8") as handle:
        handle.write(text)


def write_json(path: str, data: Any) -> None:
    """Write data to path with sorted keys, a two-space indent and a newline."""
    write_text(path, json.dumps(data, indent=2, sort_keys=True) + "\n")


def check_out_dir(path: str) -> None:
    """Raise InputError unless path is absent or an empty directory."""
    if os.path.lexists(path) and not (os.path.isdir(path) and not os.path.islink(path)
                                      and not os.listdir(path)):
        raise InputError(f"{path} exists and is not an empty directory")


def read_host_file(path: str) -> str:
    """Return the text of a file on the host."""
    try:
        with open(path, encoding="utf-8", errors="replace") as handle:
            return handle.read()
    except OSError as exc:
        raise InputError(f"cannot read {path}: {exc.strerror}") from exc


def api_environment() -> tuple[dict, ssl.SSLContext | None]:
    """Return the OS_* variables collect needs and the TLS context of OS_CACERT."""
    env = dict(os.environ)
    for name in ("OS_AUTH_URL", "OS_USERNAME", "OS_PASSWORD", "OS_PROJECT_NAME"):
        if not env.get(name):
            raise InputError(f"{name} is not set; set it or pass --skip-api")
    cacert = env.get("OS_CACERT")
    if not cacert:
        return env, None
    try:
        return env, ssl.create_default_context(cafile=cacert)
    except (OSError, ssl.SSLError) as exc:
        raise InputError(f"OS_CACERT {cacert}: {exc}") from exc


def write_bundle(out: str, files: dict[str, str], facts: dict, api: dict | None) -> None:
    """Write the bundle into a directory beside out and rename it to out."""
    tmp = tempfile.mkdtemp(prefix=".keystone-preflight-", dir=os.path.dirname(out))
    try:
        for relative, text in files.items():
            path = os.path.join(tmp, relative)
            os.makedirs(os.path.dirname(path), exist_ok=True)
            write_text(path, text)
        write_json(os.path.join(tmp, "facts.json"), facts)
        if api is not None:
            write_json(os.path.join(tmp, "api.json"), api)
        if os.path.isdir(out):
            os.rmdir(out)
        os.rename(tmp, out)
    except OSError as exc:
        shutil.rmtree(tmp, ignore_errors=True)
        raise InputError(f"cannot write {out}: {exc}") from exc


def cmd_collect(args: argparse.Namespace) -> int:
    """Record the Keystone behind --exec in the bundle directory --out."""
    container = Container(args.exec_prefix)
    out = os.path.abspath(args.out)
    check_out_dir(out)
    if not os.path.isdir(os.path.dirname(out)):
        raise InputError(f"{os.path.dirname(out)} does not exist")
    crontab = read_host_file(args.fernet_crontab) if args.fernet_crontab else None
    httpd = read_host_file(args.httpd_conf) if args.httpd_conf else None
    env, context = (None, None) if args.skip_api else api_environment()

    files: dict[str, str] = {}
    redacted: list[dict] = []
    conf = container.read(["cat", CONF_PATH]) or ""
    if not conf.strip():
        raise ReadError(f"{CONF_PATH} is empty")
    files["keystone.conf"], found = redact_ini(conf, "keystone.conf", CONF_PATH)
    redacted += found
    values = ini_values(parse_ini(conf, CONF_PATH, ReadError))

    version = read_version(container)
    alembic_versions = read_alembic_versions(container, read_interpreter(container))

    fernet = posixpath.join(CONF_DIR, last(values, "fernet_tokens", "key_repository") or FERNET_REPOSITORY)
    fernet_keys = file_names(container.read(["ls", "-1", fernet]))
    credential = posixpath.join(CONF_DIR, last(values, "credential", "key_repository") or CREDENTIAL_REPOSITORY)
    credential_keys = file_names(container.read(["ls", "-1", credential], optional=True))

    policy_file = None
    configured = last(values, "oslo_policy", "policy_file")
    for candidate in ([configured] if configured else POLICY_FILES):
        path = posixpath.join(CONF_DIR, candidate)
        text = container.read(["cat", path], optional=True)
        if text is not None:
            policy_file = "policy.json" if path.endswith(".json") else "policy.yaml"
            files[policy_file] = text
            break

    domain_dir = posixpath.join(CONF_DIR, last(values, "identity", "domain_config_dir") or DOMAIN_CONFIG_DIR)
    for name in file_names(container.read(["ls", "-1", domain_dir], optional=True)):
        if DOMAIN_FILE.match(name):
            path = posixpath.join(domain_dir, name)
            text = container.read(["cat", path]) or ""
            files["domains/" + name], found = redact_ini(text, "domains/" + name, path)
            redacted += found

    if crontab is not None:
        files["fernet-crontab"] = crontab
    if httpd is not None:
        files["httpd-keystone.conf"], found = redact_httpd(httpd, "httpd-keystone.conf")
        redacted += found

    api = read_api(env, context) if env is not None else None

    facts = {
        "version": 1,
        "name": args.name or socket.gethostname(),
        "keystone_version": version,
        "alembic_versions": alembic_versions,
        "fernet": {"repository": fernet, "key_files": fernet_keys},
        "credential": {"repository": credential, "key_files": credential_keys},
        "policy_file": policy_file,
        "redacted": redacted,
    }
    write_bundle(out, files, facts, api)
    domains = sum(1 for name in files if name.startswith("domains/"))
    print(f"collect: Keystone {version}, alembic_version {' '.join(alembic_versions) or 'empty'}, "
          f"{len(fernet_keys)} Fernet key file(s), {len(credential_keys)} credential key file(s), "
          f"policy file {policy_file or 'none'}, {domains} domain file(s), "
          f"{len(redacted)} redacted value(s), API record {'written' if api else 'skipped'}")
    print(f"wrote {out}")
    return EXIT_OK



def main(argv: list[str] | None = None) -> int:
    """Dispatch collect."""
    parser = argparse.ArgumentParser(
        prog="keystone-preflight.py",
        description="Map an existing Keystone to the fields of a ControlPlane.")
    sub = parser.add_subparsers(dest="command", required=True)

    collect = sub.add_parser("collect", help="record a Keystone through the container engine")
    collect.add_argument("--exec", dest="exec_prefix", required=True, metavar="PREFIX",
                         help="the command prefix that runs a command in the Keystone container")
    collect.add_argument("--out", required=True, help="the bundle directory; absent or empty")
    collect.add_argument("--name", help="the label of the host; default: the host name")
    collect.add_argument("--fernet-crontab", metavar="FILE", help="the crontab of the Fernet rotation")
    collect.add_argument("--httpd-conf", metavar="FILE", help="the Apache file of Keystone")
    collect.add_argument("--skip-api", action="store_true", help="do not read the identity API")

    args = parser.parse_args(argv)
    commands = {"collect": cmd_collect}
    try:
        return commands[args.command](args)
    except InputError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return EXIT_INPUT
    except ReadError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return EXIT_JUDGED


if __name__ == "__main__":
    sys.exit(main())
