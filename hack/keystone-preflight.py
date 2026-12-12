#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""Map an existing Keystone to the fields of a CobaltCore OpenStack ControlPlane.

The preflight of a Keystone takeover reads a Keystone that CobaltCore
OpenStack does not run, changes nothing, and judges what a Managed-mode
ControlPlane has to carry to take it over.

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

``report`` runs in a checkout, because it reads the option catalog under
operators/keystone/api/v1alpha1/catalogs/. It judges one or more bundles, one
per Keystone host, against the release --release, prints one finding per
line and, with --out, writes report.json, the ControlPlane fragment
controlplane-fragment.yaml and the policy ConfigMap policy-configmap.yaml.

``tables`` prints the tables report judges with as one JSON object, which the
tests compare with the operators.

Exit codes: 0 success, for report no stop; 1 a judged failure (collect: a
read of the existing installation failed; report: at least one stop); 2 an
input error. No password, token or key content is printed or written. Only
the standard library is used, in the syntax of Python 3.9.
docs/reference/keystone/keystone-preflight.md describes the steps, the rules
and the files.
"""

from __future__ import annotations

import argparse
import http.client
import json
import math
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
from dataclasses import dataclass, field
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
HTTPD_DIRECTIVE = re.compile(r"^(\s*)([A-Za-z][A-Za-z0-9_]*)(\s+)(\S.*?)\s*$")

KEYSTONE_SPEC = "spec.services.keystone."
EXTRA_CONFIG = KEYSTONE_SPEC + "extraConfig."
BACKEND = "KeystoneIdentityBackend:"
POLICY_CONFIGMAP = "keystone-preflight-policy"
OWNED_NOTE = "admission answers this override of an operator-owned key with a warning"

DAY = 86400
WEEK = 7 * DAY
DEFAULT_EXPIRATION = 3600
DEFAULT_ALLOW_EXPIRED_WINDOW = 172800
DEFAULT_MAX_ACTIVE_KEYS = 3
ROTATION_CANDIDATES = ((DAY, "24h"), (WEEK, "168h"))

# The release of a Keystone is the row of its major version: 29.0.0 and
# 30.0.0 end their migration branches at the same heads.
RELEASES = [
    {"release": "2026.1", "keystone_major": 29,
     "expand_head": "742c857f1dfb", "contract_head": "c88cdce8f248"},
    {"release": "2026.2", "keystone_major": 30,
     "expand_head": "742c857f1dfb", "contract_head": "c88cdce8f248"},
]

# Rule 5: options compared by effective value. "default" is Keystone's value
# when keystone.conf lacks the option; "cobaltcore" is what the
# keystone-operator renders. oslo.policy 6.0 of 2026.2 removed enforce_scope,
# and the catalog check of rule 5 handles that.
COMPARE = [
    {"section": "token", "key": "provider",
     "cobaltcore": "fernet", "default": "fernet", "owned": True},
    {"section": "oslo_middleware", "key": "enable_proxy_headers_parsing",
     "cobaltcore": "true", "default": "false", "owned": True},
    {"section": "oslo_policy", "key": "enforce_new_defaults",
     "cobaltcore": "true", "default": "true", "owned": True},
    {"section": "oslo_policy", "key": "enforce_scope",
     "cobaltcore": "true", "default": "true", "owned": True},
    {"section": "identity", "key": "default_domain_id",
     "cobaltcore": "default", "default": "default", "owned": True},
    {"section": "cache", "key": "enabled",
     "cobaltcore": "true", "default": "false", "owned": False},
    {"section": "fernet_tokens", "key": "max_active_keys",
     "cobaltcore": "3", "default": "3", "owned": True},
]
# The Fernet keys the ControlPlane keeps: the COMPARE row above.
CONTROLPLANE_MAX_ACTIVE_KEYS = int(next(row["cobaltcore"] for row in COMPARE
                                        if (row["section"], row["key"]) == ("fernet_tokens", "max_active_keys")))

# Rule 1: plumbing CobaltCore OpenStack provides itself. A key "*" stands for
# every key of the section; a third element is a note for that key. The
# notifications group applies only while [oslo_messaging_notifications]
# driver is noop or absent.
NOT_CARRIED = [
    {"group": "logging",
     "reason": "the keystone-operator renders the logging options, and Keystone logs to the container's stderr",
     "keys": [["DEFAULT", "debug"], ["DEFAULT", "log_file"], ["DEFAULT", "log_dir"],
              ["DEFAULT", "use_stderr"], ["DEFAULT", "use_journal"], ["DEFAULT", "use_syslog"],
              ["DEFAULT", "default_log_levels"], ["DEFAULT", "log_config_append"],
              ["DEFAULT", "keystone_user"], ["DEFAULT", "keystone_group"]]},
    {"group": "database",
     "reason": "the ControlPlane renders the database options for spec.infrastructure.database",
     "keys": [["database", "*"]]},
    {"group": "cache",
     "reason": "the ControlPlane renders the cache backend and servers for spec.infrastructure.cache",
     "keys": [["cache", "backend"], ["cache", "memcache_servers"], ["memcache", "servers"]]},
    {"group": "paths and switches",
     "reason": "the keystone-operator renders these paths and switches for the files it mounts",
     "keys": [["fernet_tokens", "key_repository"], ["credential", "key_repository"],
              ["credential", "max_active_keys",
               "Keystone has no such option and keeps three credential keys"],
              ["paste_deploy", "config_file"], ["oslo_policy", "policy_file"],
              ["identity", "domain_config_dir"], ["identity", "domain_specific_drivers_enabled"],
              ["federation", "sso_callback_template"]]},
    {"group": "messaging",
     "reason": "a Keystone on CobaltCore OpenStack has no message bus",
     "keys": [["DEFAULT", "transport_url"], ["oslo_messaging_rabbit", "*"]]},
    {"group": "notifications",
     "reason": "the notification driver is noop or absent, so Keystone sends no notification",
     "keys": [["oslo_messaging_notifications", "*"]]},
]

# Rules 3 and 4: keys with a rule of their own.
SPECIAL = [
    {"section": "federation", "key": "trusted_dashboard", "rule": 3, "class": "unmapped",
     "target": None,
     "reason": "the ControlPlane derives the value from spec.services.horizon, and one extraConfig value cannot carry several origins"},
    {"section": "auth", "key": "methods", "rule": 4, "class": "mapped",
     "target": EXTRA_CONFIG + "auth.methods",
     "reason": "the auth methods as written; " + OWNED_NOTE},
    {"section": "openid", "key": "remote_id_attribute", "rule": 4, "class": "mapped",
     "target": BACKEND + "spec.oidc.remoteIDAttribute",
     "reason": "the attribute of every OIDC backend"},
    {"section": "federation", "key": "remote_id_attribute", "rule": 4, "class": "not-carried",
     "target": None,
     "reason": "the keystone-operator renders [openid] remote_id_attribute once an OIDC backend attaches"},
]

# Identity backends (docs/reference/keystone/keystone-preflight.md): the [ldap]
# options renderDomainConf writes from typed fields.
LDAP_FIELDS = [
    {"option": "url", "field": "spec.ldap.url"},
    {"option": "suffix", "field": "spec.ldap.suffix"},
    {"option": "user", "field": "spec.ldap.bindCredentialsSecretRef",
     "note": "the Secret key username"},
    {"option": "password", "field": "spec.ldap.bindCredentialsSecretRef",
     "note": "the Secret key password"},
    {"option": "user_tree_dn", "field": "spec.ldap.users.treeDN"},
    {"option": "user_filter", "field": "spec.ldap.users.filter"},
    {"option": "user_objectclass", "field": "spec.ldap.users.objectClass"},
    {"option": "user_id_attribute", "field": "spec.ldap.users.idAttribute"},
    {"option": "user_name_attribute", "field": "spec.ldap.users.nameAttribute"},
    {"option": "user_mail_attribute", "field": "spec.ldap.users.mailAttribute"},
    {"option": "group_tree_dn", "field": "spec.ldap.groups.treeDN"},
    {"option": "group_filter", "field": "spec.ldap.groups.filter"},
    {"option": "group_objectclass", "field": "spec.ldap.groups.objectClass"},
    {"option": "group_id_attribute", "field": "spec.ldap.groups.idAttribute"},
    {"option": "group_name_attribute", "field": "spec.ldap.groups.nameAttribute"},
    {"option": "group_member_attribute", "field": "spec.ldap.groups.memberAttribute"},
    {"option": "tls_cacertfile", "field": "spec.ldap.tls.caBundleSecretRef",
     "note": "a Secret whose key ca.crt holds the file"},
    {"option": "use_pool", "field": "spec.ldap.pool.enabled"},
    {"option": "pool_size", "field": "spec.ldap.pool.size"},
]

# Identity backends: the mod_auth_openidc directives of httpd-keystone.conf.
OIDC_MAPPED = {"oidcresponsetype": "spec.oidc.responseType", "oidcscope": "spec.oidc.scopes"}
OIDC_NOT_CARRIED = ("OIDCClaimPrefix", "OIDCMetadataDir", "OIDCRedirectURI",
                    "OIDCDiscoverURL", "OIDCXForwardedHeaders", "OIDCCryptoPassphrase")

SECTIONS = ("Release", "Schema", "Catalog", "Admin identity", "Fernet keys",
            "Credential keys", "Configuration", "Policy", "Identity backends")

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


# ---------------------------------------------------------------------------
# report: bundles
# ---------------------------------------------------------------------------


@dataclass
class Bundle:
    """One collected bundle."""

    path: str
    label: str
    facts: dict
    conf: dict
    policy: str | None
    domains: dict
    crontab: str | None
    httpd: str | None
    api: dict | None


def load_json(path: str) -> Any:
    """Return the JSON in path; InputError when it cannot be read."""
    try:
        with open(path, encoding="utf-8") as handle:
            return json.load(handle)
    except (OSError, ValueError) as exc:
        raise InputError(f"cannot read {path}: {exc}") from exc


def read_optional(path: str) -> str | None:
    """Return the text of a bundle file, or None when it does not exist."""
    if not os.path.exists(path):
        return None
    return read_host_file(path)


def load_bundle(path: str) -> Bundle:
    """Return the bundle in the directory path."""
    facts_path = os.path.join(path, "facts.json")
    if not os.path.isfile(facts_path):
        raise InputError(f"{path} holds no facts.json")
    facts = load_json(facts_path)
    if not isinstance(facts, dict) or facts.get("version") != 1:
        raise InputError(f"{facts_path} is not a facts.json of version 1")
    if not (isinstance(facts.get("keystone_version"), str) and VERSION.fullmatch(facts["keystone_version"])
            and isinstance(facts.get("alembic_versions"), list)
            and all(isinstance(v, str) for v in facts["alembic_versions"])
            and isinstance((facts.get("fernet") or {}).get("key_files"), list)
            and isinstance((facts.get("credential") or {}).get("key_files"), list)
            and isinstance(facts.get("redacted"), list)
            and facts.get("policy_file") in (None,) + POLICY_FILES):
        raise InputError(f"{facts_path} lacks a field of version 1 or holds a wrong type")
    conf_path = os.path.join(path, "keystone.conf")
    if not os.path.isfile(conf_path):
        raise InputError(f"{path} holds no keystone.conf")
    conf = ini_values(parse_ini(read_host_file(conf_path), conf_path, InputError))
    policy = None
    if facts["policy_file"]:
        policy = read_optional(os.path.join(path, facts["policy_file"]))
        if policy is None:
            raise InputError(f"{path} holds no {facts['policy_file']}, which facts.json names")
    domains = {}
    domain_dir = os.path.join(path, "domains")
    if os.path.isdir(domain_dir):
        for name in sorted(os.listdir(domain_dir)):
            match = DOMAIN_FILE.match(name)
            if match:
                file = os.path.join(domain_dir, name)
                domains[match.group(1)] = ini_values(parse_ini(read_host_file(file), file, InputError))
    api_path = os.path.join(path, "api.json")
    api = load_json(api_path) if os.path.exists(api_path) else None
    if api is not None and not isinstance(api, dict):
        raise InputError(f"{api_path} holds no JSON object")
    return Bundle(path=path, label=str(facts.get("name") or path), facts=facts, conf=conf,
                  policy=policy, domains=domains,
                  crontab=read_optional(os.path.join(path, "fernet-crontab")),
                  httpd=read_optional(os.path.join(path, "httpd-keystone.conf")), api=api)


def release_row(release: str) -> dict:
    """Return the RELEASES row of a release."""
    for row in RELEASES:
        if row["release"] == release:
            return row
    raise InputError(f"unknown release {release}; known: {', '.join(r['release'] for r in RELEASES)}")


def load_catalog(release: str) -> dict:
    """Return the sections of the option catalog of a release in this checkout."""
    root = os.path.dirname(os.path.dirname(os.path.realpath(__file__)))
    path = os.path.join(root, "operators", "keystone", "api", "v1alpha1", "catalogs", f"{release}.json")
    if not os.path.isfile(path):
        raise InputError(f"no option catalog at {path}; run report from a checkout")
    catalog = load_json(path)
    if not isinstance(catalog, dict) or not isinstance(catalog.get("sections"), dict):
        raise InputError(f"{path} holds no sections")
    return catalog["sections"]


def major(version: str) -> int:
    """Return the major of a version."""
    return int(version.split(".")[0])


def existing_release(version: str) -> str:
    """Return the release whose Keystone major the version has, or unknown."""
    for row in RELEASES:
        if row["keystone_major"] == major(version):
            return row["release"]
    return "unknown"


# ---------------------------------------------------------------------------
# report: findings
# ---------------------------------------------------------------------------


@dataclass
class Finding:
    """One finding of the report; group is the text section it prints in.

    A group that is not in SECTIONS raises ValueError, because the text
    report would leave the finding out.
    """

    id: str
    cls: str
    source: str
    message: str
    group: str
    target: str | None = None
    value: str | None = None

    def __post_init__(self) -> None:
        """Reject a group the text report does not print."""
        if self.group not in SECTIONS:
            raise ValueError(f"finding {self.id}: unknown text section {self.group!r}")

    def as_dict(self) -> dict:
        """Return the finding as report.json carries it."""
        return {"id": self.id, "class": self.cls, "source": self.source,
                "target": self.target, "value": self.value, "message": self.message}

    def line(self) -> str:
        """Return the text line of the finding."""
        text = f"{self.cls.upper()} {self.id}: {self.message}"
        if self.cls == "mapped":
            text += f" -> {self.target} = {self.value}"
        return text.replace("\n", "\\n")


def mapped_extra(fid: str, message: str, section: str, key: str, value: str) -> Finding:
    """Return a finding mapped to spec.services.keystone.extraConfig.<section>.<key>."""
    return Finding(fid, "mapped", "keystone.conf", message, "Configuration",
                   EXTRA_CONFIG + f"{section}.{key}", value)


def shown(values: list[str] | None) -> str:
    """Return values for a message: comma-separated, <absent> for none."""
    return ", ".join(values) if values else "<absent>"


@dataclass
class Report:
    """The judged bundles."""

    findings: list[Finding] = field(default_factory=list)
    info: dict = field(default_factory=dict)
    record: dict = field(default_factory=dict)

    def add(self, finding: Finding) -> None:
        """Add a finding."""
        self.findings.append(finding)

    def note(self, group: str, line: str) -> None:
        """Add an info line to a text section; ValueError for a section not in SECTIONS."""
        if group not in SECTIONS:
            raise ValueError(f"note {line.strip()!r}: unknown text section {group!r}")
        self.info.setdefault(group, []).append(line)

    def count(self, cls: str) -> int:
        """Return the number of findings of a class."""
        return sum(1 for finding in self.findings if finding.cls == cls)


def judge_release(report: Report, target: dict, bundles: list[Bundle]) -> None:
    """Judge the release and the schema of the first bundle against target."""
    first = bundles[0]
    version = first.facts["keystone_version"]
    existing = existing_release(version)
    report.note("Release", f"  {first.label}: Keystone {version}, release {existing}")
    report.record["release"] = {"target": target["release"], "existing": existing,
                                "keystone_version": version}
    if existing == target["release"]:
        report.add(Finding("release", "equal", "facts.json",
                           f"Keystone {version} is release {existing}, the release of the ControlPlane",
                           "Release"))
    else:
        report.add(Finding("release.differs", "stop", "facts.json",
                           f"Keystone {version} is release {existing}, and the ControlPlane would run "
                           f"{target['release']}", "Release"))

    heads = sorted({target["expand_head"], target["contract_head"]})
    found = sorted(set(first.facts["alembic_versions"]))
    report.note("Schema", f"  alembic_version of {first.label}: {', '.join(found) or 'empty'}")
    report.record["schema"] = {"alembic_versions": found, "expand_head": target["expand_head"],
                               "contract_head": target["contract_head"], "equal": found == heads}
    if found == heads:
        report.add(Finding("schema", "equal", "facts.json",
                           f"alembic_version holds the expand head {target['expand_head']} and the "
                           f"contract head {target['contract_head']} of {target['release']}", "Schema"))
    else:
        report.add(Finding("schema.differs", "stop", "facts.json",
                           f"alembic_version holds {', '.join(found) or 'nothing'}, and "
                           f"{target['release']} ends at the expand head {target['expand_head']} and the "
                           f"contract head {target['contract_head']}", "Schema"))


def compare_ini(report: Report, bundles: list[Bundle], file: str, files: list[dict], group: str) -> None:
    """Add an unmapped hosts finding for every key the bundles disagree on."""
    keys = list(dict.fromkeys(key for values in files for key in values))
    first = bundles[0].label
    for section, key in keys:
        per_bundle = [values.get((section, key)) for values in files]
        if any(values != per_bundle[0] for values in per_bundle):
            report.add(Finding(f"hosts.{file}.{section}.{key}", "unmapped", "bundles",
                               "; ".join(f"{b.label}: {shown(v)}" for b, v in zip(bundles, per_bundle))
                               + f"; the value of {first} is evaluated", group))


def judge_hosts(report: Report, bundles: list[Bundle]) -> None:
    """Judge whether the bundles describe one Keystone."""
    if len(bundles) < 2:
        return
    first = bundles[0].label
    versions = "; ".join(f"{b.label}: {b.facts['keystone_version']}" for b in bundles)
    if len({major(b.facts["keystone_version"]) for b in bundles}) > 1:
        report.add(Finding("hosts.release", "stop", "bundles",
                           f"the hosts run Keystone majors that differ ({versions})", "Release"))
    elif len({b.facts["keystone_version"] for b in bundles}) > 1:
        report.add(Finding("hosts.keystone-version", "unmapped", "bundles",
                           f"the hosts run Keystone versions that differ ({versions}); the version of "
                           f"{first} is evaluated", "Release"))
    if len({tuple(sorted(set(b.facts["alembic_versions"]))) for b in bundles}) > 1:
        report.add(Finding("hosts.schema", "stop", "bundles",
                           "the hosts read alembic_version rows that differ ("
                           + "; ".join(f"{b.label}: {', '.join(sorted(b.facts['alembic_versions'])) or 'empty'}"
                                       for b in bundles) + ")", "Schema"))
    compare_ini(report, bundles, "keystone.conf", [b.conf for b in bundles], "Configuration")
    policies = [(b.facts["policy_file"], b.policy) for b in bundles]
    if any(policy != policies[0] for policy in policies):
        name = next((p[0] for p in policies if p[0]), "policy.yaml")
        report.add(Finding(f"hosts.{name}", "unmapped", "bundles",
                           "; ".join(f"{b.label}: " + (f"{p[0]} of {len(p[1].splitlines())} lines" if p[0]
                                                       else "no policy file")
                                     for b, p in zip(bundles, policies))
                           + f"; the file of {first} is evaluated", "Policy"))
    domains = sorted({name for b in bundles for name in b.domains})
    for domain in domains:
        file = f"keystone.{domain}.conf"
        if any(domain not in b.domains for b in bundles):
            report.add(Finding(f"hosts.{file}", "unmapped", "bundles",
                               "only " + ", ".join(b.label for b in bundles if domain in b.domains)
                               + f" hold domains/{file}; the files of {first} are evaluated",
                               "Identity backends"))
        else:
            compare_ini(report, bundles, file, [b.domains[domain] for b in bundles], "Identity backends")


def not_carried_row(section: str, key: str) -> tuple[dict, list] | None:
    """Return the NOT_CARRIED group and key entry of a key, or None."""
    for group in NOT_CARRIED:
        for entry in group["keys"]:
            if entry[0] == section and entry[1] in ("*", key):
                return group, entry
    return None


def not_carried_message(section: str, key: str, values: list[str], group: dict, entry: list) -> str:
    """Return the message of a not-carried key."""
    reason = entry[2] if len(entry) > 2 else group["reason"]
    if (section, key) == ("database", "connection"):
        try:
            url = urllib.parse.urlsplit(values[-1])
            where = f"database {url.path.lstrip('/') or '<none>'} on {url.hostname}:{url.port or 3306}"
        except ValueError:
            where = "a database URL that does not parse"
        return f"{where}; {reason}"
    if (section, key) in (("cache", "memcache_servers"), ("memcache", "servers")):
        return f"servers {shown(values)}; {reason}"
    return f"{shown(values)}; {reason}"


def normalized(value: str) -> str:
    """Return a value for comparison: booleans in lower case."""
    return value.lower() if value.lower() in ("true", "false") else value


def judge_compare(row: dict, values: list[str] | None, catalog: dict, release: str) -> Finding:
    """Judge one COMPARE row by effective value."""
    section, key = row["section"], row["key"]
    fid = f"{section}.{key}"
    if key not in (catalog.get(section) or {}).get("opts", []):
        if not values:
            return Finding(fid, "equal", "keystone.conf",
                           f"absent; Keystone {release} has no option [{section}] {key}, and CobaltCore "
                           "OpenStack renders none", "Configuration")
        return Finding(fid, "unmapped", "keystone.conf",
                       f"{values[-1]} (explicit); Keystone {release} has no option [{section}] {key}",
                       "Configuration")
    existing = values[-1] if values else row["default"]
    origin = "explicit" if values else "Keystone's default"
    message = f"{existing} ({origin}), CobaltCore OpenStack renders {row['cobaltcore']}"
    if normalized(existing) == normalized(row["cobaltcore"]):
        return Finding(fid, "equal", "keystone.conf", message, "Configuration")
    if (section, key) == ("fernet_tokens", "max_active_keys"):
        return Finding(fid, "unmapped", "keystone.conf",
                       message + "; the ControlPlane projects only the rotation schedule onto the Keystone "
                       f"child, which renders its default of {row['cobaltcore']}", "Configuration")
    if row["owned"]:
        message += "; " + OWNED_NOTE
    return mapped_extra(fid, message, section, key, existing)


def judge_option(section: str, key: str, values: list[str], redacted: set, catalog: dict,
                 release: str, topics: list[str] | None) -> Finding:
    """Judge one option of keystone.conf by rules 1 to 4 and 6 to 9."""
    fid = f"{section}.{key}"
    row = not_carried_row(section, key)
    if row and not (row[0]["group"] == "notifications" and topics is not None):
        return Finding(fid, "not-carried", "keystone.conf",
                       not_carried_message(section, key, values, row[0], row[1]), "Configuration")
    if section == "oslo_messaging_notifications":
        if key == "driver":
            return Finding(fid, "unmapped", "keystone.conf",
                           f"Keystone sends notifications with driver {shown(values)} to the topics "
                           f"{shown(topics)}; a Keystone on CobaltCore OpenStack has no message bus",
                           "Configuration")
        return Finding(fid, "unmapped", "keystone.conf",
                       f"{shown(values)}; an option of the notifications that a Keystone on CobaltCore "
                       "OpenStack cannot send", "Configuration")
    for special in SPECIAL:
        if (special["section"], special["key"]) == (section, key):
            message = special["reason"]
            if special["rule"] == 3:
                message = f"{len(values)} origin(s): {shown(values)}; {message}"
            group = "Identity backends" if key == "remote_id_attribute" else "Configuration"
            return Finding(fid, special["class"], "keystone.conf", message, group, special["target"],
                           values[-1] if special["class"] == "mapped" else None)
    if (section, key) in redacted or any(REDACTED in value for value in values):
        return Finding(fid, "unmapped", "keystone.conf",
                       "collect redacted the value, and extraConfig is rendered into a ConfigMap",
                       "Configuration")
    options = catalog.get(section) or {}
    if key in options.get("opts", []):
        if len(values) > 1:
            return Finding(fid, "unmapped", "keystone.conf",
                           f"set {len(values)} times ({shown(values)}); extraConfig takes one value per key",
                           "Configuration")
        if "\n" in values[0]:
            return Finding(fid, "unmapped", "keystone.conf",
                           f"{values[0]}; the value spans several lines, and admission rejects a newline in "
                           "an extraConfig value", "Configuration")
        return mapped_extra(fid, f"an option of Keystone {release}", section, key, values[0])
    new = (options.get("deprecated") or {}).get(key)
    if new:
        return Finding(fid, "unmapped", "keystone.conf",
                       f"{shown(values)}; deprecated, Keystone {release} reads it as {new}", "Configuration")
    return Finding(fid, "unmapped", "keystone.conf",
                   f"{shown(values)}; not an option of Keystone {release}", "Configuration")


def judge_config(report: Report, bundle: Bundle, catalog: dict, release: str) -> None:
    """Add one finding per (section, key) of keystone.conf and per COMPARE row it lacks."""
    redacted = {(r.get("section"), r.get("key")) for r in bundle.facts["redacted"]
                if isinstance(r, dict) and r.get("file") == "keystone.conf"}
    # topics stays None while the notification driver is noop or absent.
    drivers = bundle.conf.get(("oslo_messaging_notifications", "driver")) or []
    topics = None
    if any(driver.strip().lower() != "noop" for driver in drivers):
        topics = bundle.conf.get(("oslo_messaging_notifications", "topics")) or ["notifications"]
    compare = {(row["section"], row["key"]): row for row in COMPARE}
    for (section, key), values in bundle.conf.items():
        row = compare.get((section, key))
        if row:
            report.add(judge_compare(row, values, catalog, release))
        else:
            report.add(judge_option(section, key, values, redacted, catalog, release, topics))
    for (section, key), row in compare.items():
        if (section, key) not in bundle.conf:
            report.add(judge_compare(row, None, catalog, release))


def integer(bundle: Bundle, section: str, key: str, default: int) -> int:
    """Return an integer option of keystone.conf, or its default."""
    value = last(bundle.conf, section, key)
    if value is None:
        return default
    try:
        return int(value)
    except ValueError as exc:
        raise InputError(f"{bundle.path}: [{section}] {key} is not an integer: {value}") from exc


def runs_per_week(line: str) -> int | None:
    """Return the runs a week of a crontab line, or None for another shape."""
    fields = line.split(None, 5)
    if len(fields) < 6 or fields[2] != "*" or fields[3] != "*":
        return None
    minute, hour, weekday = fields[0], fields[1], fields[4]
    if minute.isdigit() and hour.isdigit() and weekday.isdigit():
        return 1
    if minute.isdigit() and hour.isdigit() and weekday == "*":
        return 7
    if minute.isdigit() and hour == "*" and weekday == "*":
        return 168
    return None


def keys_needed(lifetime: int, rotation: float) -> int:
    """Return the active Fernet keys a token lifetime needs at a rotation interval."""
    return math.ceil(lifetime / rotation) + 2


def judge_fernet(report: Report, bundles: list[Bundle]) -> None:
    """Judge the Fernet rotation and record the Fernet and credential keys."""
    first = bundles[0]
    keys = len(first.facts["fernet"]["key_files"])
    active = integer(first, "fernet_tokens", "max_active_keys", DEFAULT_MAX_ACTIVE_KEYS)
    expiration = integer(first, "token", "expiration", DEFAULT_EXPIRATION)
    window = integer(first, "token", "allow_expired_window", DEFAULT_ALLOW_EXPIRED_WINDOW)
    lines = [line.strip() for b in bundles for line in (b.crontab or "").splitlines()
             if "fernet-rotate" in line and line.strip() and not line.strip().startswith("#")]
    runs = [runs_per_week(line) for line in lines]
    odd = next((line for line, count in zip(lines, runs) if count is None), None)
    interval = None
    if lines and odd is None:
        interval = WEEK / sum(runs)
        interval = int(interval) if interval.is_integer() else interval
    report.record["fernet"] = {"key_files": keys, "max_active_keys": active, "expiration": expiration,
                               "allow_expired_window": window, "rotation_interval": interval}
    report.note("Fernet keys", f"  key files: {keys}")
    report.note("Fernet keys", f"  max_active_keys {active}, expiration {expiration} s, "
                               f"allow_expired_window {window} s")
    if interval is None:
        why = (f"the crontab line '{odd}' has no shape of Kolla-Ansible's generator" if odd
               else "no bundle holds a crontab with a fernet-rotate line")
        report.add(Finding("fernet.rotation", "unmapped", "fernet-crontab",
                           f"{why}; set spec.services.keystone.rotationInterval by hand", "Fernet keys"))
    else:
        report.note("Fernet keys", f"  rotation: every {interval} s ({len(lines)} crontab line(s))")
        lifetime = expiration + window
        fits = [(seconds, text) for seconds, text in ROTATION_CANDIDATES
                if seconds >= interval and keys_needed(lifetime, seconds) <= CONTROLPLANE_MAX_ACTIVE_KEYS]
        seconds, text = fits[0] if fits else ROTATION_CANDIDATES[-1]
        message = f"the existing Keystone rotates every {interval} s"
        if seconds != interval:
            message += (f"; the ControlPlane rotates every {seconds} s, and rotating less often never "
                        "invalidates a token")
        report.add(Finding("fernet.rotation", "mapped", "fernet-crontab", message, "Fernet keys",
                           KEYSTONE_SPEC + "rotationInterval", text))
        if not fits:
            report.add(Finding("fernet.max-active-keys-needed", "unmapped", "keystone.conf",
                               f"a token lives {expiration} s and stays valid {window} s after it expires, "
                               f"so rotation every {seconds} s needs max_active_keys "
                               f"{keys_needed(lifetime, seconds)}; the ControlPlane keeps "
                               f"{CONTROLPLANE_MAX_ACTIVE_KEYS}", "Fernet keys"))
    credential_keys = len(first.facts["credential"]["key_files"])
    report.record["credential_keys"] = {"key_files": credential_keys, "null_key": credential_keys == 0}
    report.note("Credential keys", f"  key files: {credential_keys}")
    if credential_keys == 0:
        report.note("Credential keys", "  the existing Keystone encrypts credentials with the null key")


def judge_policy(report: Report, bundle: Bundle) -> None:
    """Judge the policy file of the first bundle."""
    name = bundle.facts["policy_file"]
    text = bundle.policy
    rules = [line for line in (text or "").splitlines()
             if line.strip() and not line.strip().startswith("#")]
    if text is None:
        report.add(Finding("policy.file", "equal", "facts.json",
                           "no policy file; Keystone runs its default policy, as on CobaltCore OpenStack",
                           "Policy"))
    elif not rules or re.sub(r"\s", "", text) == "{}":
        report.add(Finding("policy.file", "equal", name,
                           f"{name} holds no rule; Keystone runs its default policy, as on CobaltCore "
                           "OpenStack", "Policy"))
    else:
        report.add(Finding("policy.file", "mapped", name,
                           f"{name} holds {len(rules)} rule line(s); report --out writes it unchanged into "
                           f"the ConfigMap {POLICY_CONFIGMAP} (policy-configmap.yaml)", "Policy",
                           KEYSTONE_SPEC + "policyOverrides.configMapRef.name", POLICY_CONFIGMAP))


def judge_identity(report: Report, bundle: Bundle) -> None:
    """Map the domain configuration files to KeystoneIdentityBackend fields."""
    fields = {row["option"]: row for row in LDAP_FIELDS}
    for domain, values in bundle.domains.items():
        source = f"domains/keystone.{domain}.conf"
        driver = last(values, "identity", "driver")
        if driver != "ldap":
            report.add(Finding(f"identity.{domain}.driver", "unmapped", source,
                               f"driver {driver or '<absent>'}; a KeystoneIdentityBackend of type LDAP takes "
                               "only the driver ldap", "Identity backends"))
            continue
        report.add(Finding(f"identity.{domain}.driver", "mapped", source,
                           f"one KeystoneIdentityBackend of type LDAP with domain.name {domain} and "
                           "domain.mode Adopt", "Identity backends", BACKEND + "spec.type", "LDAP"))
        for (section, key), found in values.items():
            if (section, key) == ("identity", "driver"):
                continue
            if section != "ldap":
                report.add(Finding(f"identity.{domain}.{section}.{key}", "unmapped", source,
                                   f"{shown(found)}; a KeystoneIdentityBackend carries [ldap] options only",
                                   "Identity backends"))
                continue
            row = fields.get(key)
            target = BACKEND + (row["field"] if row else f"spec.extraOptions.{key}")
            message = row.get("note", "a typed field") if row else "an extra option"
            report.add(Finding(f"identity.{domain}.{key}", "mapped", source, message,
                               "Identity backends", target, found[-1]))


def httpd_directives(text: str) -> dict[str, tuple[str, str]]:
    """Return the first occurrence of each OIDC directive: lower name to (name, arguments)."""
    directives: dict[str, tuple[str, str]] = {}
    for line in text.splitlines():
        match = HTTPD_DIRECTIVE.match(line)
        if match and match.group(2).lower().startswith("oidc"):
            arguments = match.group(4)
            if len(arguments) > 1 and arguments[0] == arguments[-1] == '"':
                arguments = arguments[1:-1]
            directives.setdefault(match.group(2).lower(), (match.group(2), arguments))
    return directives


def judge_federation(report: Report, bundles: list[Bundle], api: dict) -> None:
    """Map the identity providers of the API record to KeystoneIdentityBackend fields."""
    httpd = next((b.httpd for b in bundles if b.httpd is not None), None)
    directives = httpd_directives(httpd) if httpd is not None else None
    domains = {d.get("id"): d.get("name") for d in api.get("domains") or [] if isinstance(d, dict)}
    mappings = {m.get("id"): m for m in api.get("mappings") or [] if isinstance(m, dict)}
    not_carried = {name.lower() for name in OIDC_NOT_CARRIED}
    needs_httpd = False
    for provider in sorted(api.get("identity_providers") or [], key=lambda p: str(p.get("id"))):
        pid = str(provider.get("id"))
        protocols = (api.get("protocols") or {}).get(pid) or []
        openid = next((p for p in protocols if p.get("id") == "openid"), None)
        others = sorted(str(p.get("id")) for p in protocols if p.get("id") != "openid")
        if openid is None:
            report.add(Finding(f"federation.{pid}.protocol", "unmapped", "api.json",
                               f"protocols {', '.join(others) or '<none>'}; the preflight maps only the "
                               "protocol openid", "Identity backends"))
            continue
        if others:
            report.add(Finding(f"federation.{pid}.protocol", "unmapped", "api.json",
                               f"the further protocols {', '.join(others)} are not mapped", "Identity backends"))

        def mapped(key: str, field_name: str, value: str, message: str) -> None:
            report.add(Finding(f"federation.{pid}.{key}", "mapped", "api.json", message,
                               "Identity backends", BACKEND + field_name, value))

        mapped("id", "spec.oidc.identityProviderName", pid,
               "one KeystoneIdentityBackend of type OIDC")
        remote_ids = provider.get("remote_ids") or []
        if remote_ids:
            mapped("remote_ids", "spec.oidc.issuer", str(remote_ids[0]),
                   f"{len(remote_ids)} remote id(s); the first is the issuer")
        else:
            report.add(Finding(f"federation.{pid}.remote_ids", "unmapped", "api.json",
                               "no remote id; spec.oidc.issuer needs the issuer", "Identity backends"))
        domain = domains.get(provider.get("domain_id"))
        if domain:
            mapped("domain_id", "spec.domain.name", domain, f"the domain {provider.get('domain_id')}")
        else:
            report.add(Finding(f"federation.{pid}.domain_id", "unmapped", "api.json",
                               f"the domain {provider.get('domain_id')} is not in the domain list",
                               "Identity backends"))
        mapped("protocol", "spec.oidc.protocolID", "openid", "the protocol of the provider")
        mapping = mappings.get(openid.get("mapping_id"))
        if mapping is not None:
            rules = len(mapping.get("rules") or [])
            mapped("mapping", "spec.mappings", f"{rules} rules",
                   f"the mapping {openid.get('mapping_id')}; the rules are not converted")
        else:
            report.add(Finding(f"federation.{pid}.mapping", "unmapped", "api.json",
                               f"the mapping {openid.get('mapping_id')} is not in the mapping list",
                               "Identity backends"))
        if directives is None:
            needs_httpd = True
        else:
            for lower, (name, arguments) in directives.items():
                fid = f"federation.{pid}.{name}"
                if lower in OIDC_MAPPED:
                    report.add(Finding(fid, "mapped", "httpd-keystone.conf", "a directive of mod_auth_openidc",
                                       "Identity backends", BACKEND + OIDC_MAPPED[lower], arguments))
                elif lower in not_carried:
                    report.add(Finding(fid, "not-carried", "httpd-keystone.conf",
                                       f"{arguments}; the keystone-operator renders it once a backend attaches",
                                       "Identity backends"))
                else:
                    report.add(Finding(fid, "unmapped", "httpd-keystone.conf",
                                       f"{arguments}; no KeystoneIdentityBackend field", "Identity backends"))
        report.add(Finding(f"federation.{pid}.client", "unmapped", "api.json",
                           "spec.oidc.clientID and spec.oidc.clientSecretRef were not collected; they are in "
                           "the .client file of the provider's metadata folder (OIDCMetadataDir)",
                           "Identity backends"))
    if needs_httpd:
        report.add(Finding("federation.httpd-conf", "unmapped", "bundles",
                           "no bundle holds httpd-keystone.conf; run collect with --httpd-conf for the "
                           "mod_auth_openidc directives", "Identity backends"))


def judge_api(report: Report, api: dict) -> None:
    """Record the catalog and the admin identity of the API record."""
    for error in api.get("errors") or []:
        what = f"HTTP {error['status']}" if "status" in error else "truncated"
        report.add(Finding(f"api.{error.get('list')}", "unmapped", "api.json",
                           f"collect read the list {error.get('list')} as far as it came ({what})", "Catalog"))
    services = [s for s in api.get("services") or [] if s.get("type") == "identity"]
    catalog = {"identity_services": [], "regions": sorted(str(r.get("id")) for r in api.get("regions") or [])}
    for service in sorted(services, key=lambda s: str(s.get("name"))):
        endpoints = sorted(({"region": str(e.get("region_id") or e.get("region")),
                             "interface": str(e.get("interface")), "url": str(e.get("url"))}
                            for e in api.get("endpoints") or [] if e.get("service_id") == service.get("id")),
                           key=lambda e: (e["region"], e["interface"], e["url"]))
        catalog["identity_services"].append({"name": service.get("name"), "id": service.get("id"),
                                             "endpoints": endpoints})
        report.note("Catalog", f"  identity service {service.get('name')}")
        for endpoint in endpoints:
            report.note("Catalog", f"    {endpoint['region']} {endpoint['interface']} {endpoint['url']}")
    report.note("Catalog", f"  regions: {', '.join(catalog['regions']) or 'none'}")
    report.record["catalog"] = catalog
    admin = api.get("admin") or {}
    report.record["admin"] = admin
    user, project = admin.get("user") or {}, admin.get("project") or {}
    report.note("Admin identity", f"  user: {user.get('name')} (domain {user.get('domain')})")
    report.note("Admin identity", f"  project: {project.get('name')} (domain {project.get('domain')})")
    report.note("Admin identity", f"  project roles: {', '.join(admin.get('roles') or []) or 'none'}")
    report.note("Admin identity", f"  system roles: {', '.join(admin.get('system_roles') or []) or 'none'}")


def judge(release: str, catalog: dict, bundles: list[Bundle], api: dict) -> Report:
    """Return the report of the bundles for a release."""
    report = Report()
    judge_release(report, release_row(release), bundles)
    judge_hosts(report, bundles)
    judge_api(report, api)
    judge_fernet(report, bundles)
    judge_config(report, bundles[0], catalog, release)
    judge_policy(report, bundles[0])
    judge_identity(report, bundles[0])
    judge_federation(report, bundles, api)
    return report


# ---------------------------------------------------------------------------
# report: output
# ---------------------------------------------------------------------------


def render_text(report: Report) -> str:
    """Return the text report: the sections in order, then the result line."""
    out = []
    for section in SECTIONS:
        if out:
            out.append("")
        out.append(section)
        out += report.info.get(section, [])
        out += [finding.line() for finding in report.findings if finding.group == section]
    out.append("")
    stops = report.count("stop")
    if stops:
        out.append(f"RESULT: stop ({stops} stops)")
    else:
        out.append(f"RESULT: ok ({report.count('mapped')} mapped, {report.count('unmapped')} unmapped)")
    return "\n".join(out)


YAML_BARE_KEY = re.compile(r"^[A-Za-z_][A-Za-z0-9_.-]*$")
YAML_WORDS = ("y", "yes", "n", "no", "true", "false", "on", "off", "null")


def yaml_key(key: str) -> str:
    """Return a mapping key, quoted unless it is a plain word YAML reads as a string."""
    return key if YAML_BARE_KEY.match(key) and key.lower() not in YAML_WORDS else json.dumps(key)


def yaml_lines(node: dict, indent: int) -> list[str]:
    """Return the block YAML of a nested dict of strings, keys sorted."""
    lines = []
    for key in sorted(node):
        value = node[key]
        prefix = " " * indent + yaml_key(key) + ":"
        if isinstance(value, dict):
            lines += [prefix + " {}"] if not value else [prefix] + yaml_lines(value, indent + 2)
        else:
            lines.append(f"{prefix} {json.dumps(str(value))}")
    return lines


def render_fragment(release: str, findings: list[Finding]) -> str:
    """Return the ControlPlane fragment of the mapped spec.services.keystone findings.

    The path of a field is its target below spec.services.keystone, split at
    the dots; oslo.config section and option names hold none.
    """
    keystone: dict = {}
    for finding in findings:
        if finding.cls == "mapped" and (finding.target or "").startswith(KEYSTONE_SPEC):
            path = finding.target[len(KEYSTONE_SPEC):].split(".")
            node = keystone
            for part in path[:-1]:
                node = node.setdefault(part, {})
            node[path[-1]] = finding.value
    tree = {"spec": {"openStackRelease": release, "services": {"keystone": keystone}}}
    return "\n".join(yaml_lines(tree, 0)) + "\n"


def render_configmap(policy: str) -> str:
    """Return the ConfigMap that carries the policy file unchanged."""
    return ("apiVersion: v1\nkind: ConfigMap\nmetadata:\n"
            f"  name: {POLICY_CONFIGMAP}\ndata:\n  policy.yaml: {json.dumps(policy)}\n")


def cmd_report(args: argparse.Namespace) -> int:
    """Judge the bundles against --release; exit 1 on a stop."""
    release_row(args.release)
    catalog = load_catalog(args.release)
    bundles = [load_bundle(path) for path in args.bundles]
    labels = [b.label for b in bundles]
    for bundle in bundles:
        if labels.count(bundle.label) > 1:
            bundle.label = bundle.path
    api = next((b.api for b in bundles if b.api is not None), None)
    if api is None:
        raise InputError("no bundle holds api.json; run collect without --skip-api on one host")
    if args.out:
        check_out_dir(args.out)
    report = judge(args.release, catalog, bundles, api)
    print(render_text(report))
    stops = report.count("stop")
    if args.out:
        try:
            os.makedirs(args.out, exist_ok=True)
            result = {"verdict": "stop" if stops else "ok", "stops": stops,
                      "mapped": report.count("mapped"), "unmapped": report.count("unmapped")}
            write_json(os.path.join(args.out, "report.json"), {
                "version": 1, **report.record,
                "findings": [finding.as_dict() for finding in report.findings], "result": result})
            if not stops:
                write_text(os.path.join(args.out, "controlplane-fragment.yaml"),
                           render_fragment(args.release, report.findings))
                if any(f.id == "policy.file" and f.cls == "mapped" for f in report.findings):
                    write_text(os.path.join(args.out, "policy-configmap.yaml"),
                               render_configmap(bundles[0].policy or ""))
        except OSError as exc:
            raise InputError(f"cannot write {args.out}: {exc}") from exc
    return EXIT_JUDGED if stops else EXIT_OK


def cmd_tables(args: argparse.Namespace) -> int:
    """Print the tables report judges with as one JSON object."""
    del args
    print(json.dumps({"releases": RELEASES, "compare": COMPARE, "not_carried": NOT_CARRIED,
                      "ldap_fields": LDAP_FIELDS, "special": SPECIAL}, indent=2, sort_keys=True))
    return EXIT_OK


def main(argv: list[str] | None = None) -> int:
    """Dispatch collect, report and tables."""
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

    report = sub.add_parser("report", help="judge bundles against a release")
    report.add_argument("--release", required=True, help="the spec.openStackRelease of the ControlPlane")
    report.add_argument("--out", help="the directory for report.json and the fragment; absent or empty")
    report.add_argument("bundles", nargs="+", metavar="bundle", help="a directory collect wrote")

    sub.add_parser("tables", help="print the tables report judges with")

    args = parser.parse_args(argv)
    commands = {"collect": cmd_collect, "report": cmd_report, "tables": cmd_tables}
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
