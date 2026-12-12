#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify collect of hack/keystone-preflight.py, the preflight of the Keystone
# takeover, through a stub --exec prefix that serves a fake container root and
# a stub identity API on 127.0.0.1: the bundle files and facts.json, the exact
# commands it runs, no password, token or key content in the bundle, the
# optional files, the schema program (which hides the database URL and its
# password), and each failure: an empty keystone.conf, a prefix that cannot
# run, a schema error, an --out that holds a file, a missing OS_AUTH_URL, a
# closed port, a 401 and a 403.
#
# Usage: bin/bats tests/unit/hack/keystone_preflight.bats

load '../../lib/bats/common'
load '../../lib/bats/json'

TOOL="$PROJECT_ROOT/hack/keystone-preflight.py"

DB_PW="db-s3cret-value"
RABBIT_PW="rabbit-s3cret-value"
LDAP_PW="ldap-s3cret-value"
ADMIN_PW="admin-s3cret-value"
TOKEN="tok-s3cret-value"
KEY_CONTENT="fernet-key-s3cret-content"

setup() {
  require_tool python3
  TMP_DIR="$BATS_TEST_TMPDIR"
  STUB_PID=""
  export STUB_ROOT="$TMP_DIR/root"
  export STUB_LOG="$TMP_DIR/calls.log"
  export STUB_DIR="$TMP_DIR"
  export STUB_VERSION="keystone-manage 29.1.1"
  export STUB_ALEMBIC='["742c857f1dfb", "c88cdce8f248"]'
  export STUB_SCHEMA_ERROR=""
  export STUB_SHEBANG="#!/stub/python3"
  unset OS_AUTH_URL OS_USERNAME OS_PASSWORD OS_PROJECT_NAME OS_USER_DOMAIN_NAME \
    OS_PROJECT_DOMAIN_NAME OS_CACERT

  # The --exec prefix: it logs each command and runs it against STUB_ROOT.
  cat >"$TMP_DIR/stub-exec" <<'SH'
#!/bin/bash
export LC_ALL=C
printf '%s\n' "$*" >>"$STUB_LOG"
map() {
  case "$1" in
    /etc/keystone*) printf '%s%s' "$STUB_ROOT" "$1" ;;
    *) printf '%s' "$1" ;;
  esac
}
case "$1" in
  cat) exec cat "$(map "$2")" ;;
  ls) exec ls "$2" "$(map "$3")" ;;
  keystone-manage) echo "$STUB_VERSION" ;;
  sh) echo "$STUB_SHEBANG" ;;
  /stub/python3)
    cat >"$STUB_DIR/program.py"
    if [ -n "$STUB_SCHEMA_ERROR" ]; then
      echo "$STUB_SCHEMA_ERROR"
      exit 1
    fi
    echo "$STUB_ALEMBIC"
    ;;
  *)
    echo "stub-exec: unexpected command: $*" >&2
    exit 99
    ;;
esac
SH
  chmod +x "$TMP_DIR/stub-exec"

  cat >"$TMP_DIR/stub_keystone.py" <<'PY'
"""A stub of the identity API reads of keystone-preflight.py collect.

POST /v3/auth/tokens answers 201 with the token of STUB_TOKEN for the
password STUB_PASSWORD, and 401 otherwise. Each GET needs that token. The
identity provider list answers STUB_IDP_STATUS when it is set. Every request
is appended to requests.log.
"""
import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DIR = os.path.dirname(os.path.abspath(sys.argv[1]))
TOKEN = os.environ["STUB_TOKEN"]
PASSWORD = os.environ["STUB_PASSWORD"]
IDP_STATUS = int(os.environ.get("STUB_IDP_STATUS") or "200")
USER = {"id": "u1", "name": "admin", "domain": {"id": "default", "name": "Default"}}
LISTS = {
    "/v3/services": {"services": [
        {"id": "s1", "name": "keystone", "type": "identity"},
        {"id": "s2", "name": "keystone-legacy", "type": "identity"},
        {"id": "s3", "name": "nova", "type": "compute"}]},
    "/v3/endpoints": {"endpoints": [
        {"id": "e1", "service_id": "s1", "region_id": "RegionOne", "interface": "public",
         "url": "http://keystone.example:5000"},
        {"id": "e2", "service_id": "s1", "region_id": "RegionOne", "interface": "internal",
         "url": "http://keystone-internal.example:5000"},
        {"id": "e3", "service_id": "s2", "region_id": "RegionTwo", "interface": "public",
         "url": "http://keystone-legacy.example:5000"}]},
    "/v3/regions": {"regions": [{"id": "RegionOne"}, {"id": "RegionTwo"}]},
    "/v3/domains": {"domains": [{"id": "default", "name": "Default"}, {"id": "d2", "name": "corp"}]},
    "/v3/role_assignments": {"role_assignments": [
        {"role": {"id": "r1", "name": "admin"}, "user": {"id": "u1"},
         "scope": {"project": {"id": "p1", "name": "admin"}}}]},
    "/v3/system/users/u1/roles": {"roles": [{"id": "r1", "name": "admin"}]},
    "/v3/OS-FEDERATION/identity_providers": {"identity_providers": [
        {"id": "keycloak", "domain_id": "d2", "remote_ids": ["https://kc.example/realms/corp"]}]},
    "/v3/OS-FEDERATION/mappings": {"mappings": [{"id": "m1", "rules": [{}, {}]}], "truncated": True},
    "/v3/OS-FEDERATION/identity_providers/keycloak/protocols": {"protocols": [
        {"id": "openid", "mapping_id": "m1"}]},
}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def answer(self, status, body, headers=None):
        raw = json.dumps(body).encode()
        self.send_response(status)
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_POST(self):
        data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        with open(os.path.join(DIR, "requests.log"), "a") as fh:
            fh.write(f"POST {self.path}\n")
        password = data["auth"]["identity"]["password"]["user"]["password"]
        if self.path != "/v3/auth/tokens" or password != PASSWORD:
            self.answer(401, {"error": {"code": 401}})
            return
        token = {"user": USER, "roles": [{"id": "r1", "name": "admin"}, {"id": "r2", "name": "member"}],
                 "project": {"id": "p1", "name": "admin", "domain": {"id": "default", "name": "Default"}}}
        self.answer(201, {"token": token}, {"X-Subject-Token": TOKEN})

    def do_GET(self):
        path = self.path.split("?")[0]
        with open(os.path.join(DIR, "requests.log"), "a") as fh:
            fh.write(f"GET {self.path}\n")
        if self.headers.get("X-Auth-Token") != TOKEN:
            self.answer(401, {"error": {"code": 401}})
        elif path == "/v3/OS-FEDERATION/identity_providers" and IDP_STATUS != 200:
            self.answer(IDP_STATUS, {"error": {"code": IDP_STATUS}})
        elif path in LISTS:
            self.answer(200, LISTS[path])
        else:
            self.answer(404, {"error": {"code": 404}})


server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(sys.argv[1] + ".tmp", "w") as fh:
    fh.write(str(server.server_address[1]))
os.rename(sys.argv[1] + ".tmp", sys.argv[1])
server.serve_forever()
PY
}

teardown() {
  if [ -n "$STUB_PID" ]; then
    kill "$STUB_PID" 2>/dev/null || true
  fi
  common_teardown
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# tool <args...> — run keystone-preflight.py; OUT holds stdout and stderr, RC
# the exit code.
tool() {
  RC=0
  OUT="$(python3 "$TOOL" "$@" 2>&1)" || RC=$?
}

# fake_root — a container root with keystone.conf, two Fernet keys, three
# credential keys, a policy file and one LDAP domain file.
fake_root() {
  local etc="$STUB_ROOT/etc/keystone"
  mkdir -p "$etc/fernet-keys" "$etc/credential-keys" "$etc/domains"
  cat >"$etc/keystone.conf" <<EOF
[DEFAULT]
debug = False
transport_url = rabbit://openstack:$RABBIT_PW@rabbit-0.example:5672,openstack:$RABBIT_PW@rabbit-1.example:5672//

[database]
connection = mysql+pymysql://keystone:$DB_PW@mariadb.example:3306/keystone

[token]
expiration = 86400
EOF
  printf '%s' "$KEY_CONTENT" >"$etc/fernet-keys/0"
  printf '%s' "$KEY_CONTENT" >"$etc/fernet-keys/1"
  printf '%s' "$KEY_CONTENT" >"$etc/credential-keys/0"
  printf '%s' "$KEY_CONTENT" >"$etc/credential-keys/1"
  printf '%s' "$KEY_CONTENT" >"$etc/credential-keys/2"
  printf '%s\n' '"identity:list_users": "role:admin"' >"$etc/policy.yaml"
  cat >"$etc/domains/keystone.corp.conf" <<EOF
[identity]
driver = ldap

[ldap]
url = ldap://ldap.example
user = cn=admin,dc=example,dc=org
password = $LDAP_PW
EOF
  printf '%s\n' 'not a domain file' >"$etc/domains/README"
}

# api_env — the admin-openrc.sh variables against the stub API.
api_env() {
  export OS_AUTH_URL="$KEYSTONE" OS_USERNAME=admin OS_PASSWORD="$ADMIN_PW" OS_PROJECT_NAME=admin
}

# start_api [VAR=value...] — start the stub identity API; KEYSTONE is its root
# without /v3.
start_api() {
  # 3>&- keeps the stub off the descriptor bats waits on.
  env STUB_TOKEN="$TOKEN" STUB_PASSWORD="$ADMIN_PW" "$@" \
    python3 -I "$TMP_DIR/stub_keystone.py" "$TMP_DIR/port" 3>&- &
  STUB_PID=$!
  local _
  for _ in $(seq 1 100); do
    if [ -f "$TMP_DIR/port" ]; then
      KEYSTONE="http://127.0.0.1:$(cat "$TMP_DIR/port")"
      return 0
    fi
    sleep 0.1
  done
  fail "the stub API wrote no port"
}

# A free localhost port nobody listens on.
closed_port() {
  python3 -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'
}

# collect <out> [args...] — run collect through the stub prefix.
collect() {
  local out="$1"
  shift
  tool collect --exec "$TMP_DIR/stub-exec" --out "$out" --name host-a "$@"
}

# kolla_conf — the keystone.conf Kolla-Ansible renders by default, as collect
# writes it.
@test "collect records a Keystone root in a bundle" {
  fake_root
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 0" "0" "$RC"
  local facts="$TMP_DIR/bundle/facts.json"
  assert_eq "facts.json is version 1" "1" "$(json_field "$facts" 'd["version"]')"
  assert_eq "the version keystone-manage printed" '"29.1.1"' "$(json_field "$facts" 'd["keystone_version"]')"
  assert_eq "the alembic versions the schema program printed" '["742c857f1dfb", "c88cdce8f248"]' \
    "$(json_field "$facts" 'd["alembic_versions"]')"
  assert_eq "the two Fernet key files" '["0", "1"]' "$(json_field "$facts" 'd["fernet"]["key_files"]')"
  assert_eq "the three credential key files" '["0", "1", "2"]' \
    "$(json_field "$facts" 'd["credential"]["key_files"]')"
  assert_eq "the policy file" '"policy.yaml"' "$(json_field "$facts" 'd["policy_file"]')"
  assert_eq "--name labels the bundle" '"host-a"' "$(json_field "$facts" 'd["name"]')"
  assert_eq "the bundle files" "domains/keystone.corp.conf facts.json keystone.conf policy.yaml" \
    "$(cd "$TMP_DIR/bundle" && find . -type f | sed 's|^\./||' | LC_ALL=C sort | xargs)"
  assert_eq "the policy file is verbatim" "$(cat "$STUB_ROOT/etc/keystone/policy.yaml")" \
    "$(cat "$TMP_DIR/bundle/policy.yaml")"
  assert_contains "the summary names the version" "$OUT" "collect: Keystone 29.1.1"
}

@test "collect runs only the reads of the container and opens no key file" {
  fake_root
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 0" "0" "$RC"
  assert_eq "the commands collect ran" "cat /etc/keystone/keystone.conf
keystone-manage --version
sh -c head -n 1 \"\$(command -v keystone-manage)\"
/stub/python3 -
ls -1 /etc/keystone/fernet-keys
ls -1 /etc/keystone/credential-keys
cat /etc/keystone/policy.yaml
ls -1 /etc/keystone/domains
cat /etc/keystone/domains/keystone.corp.conf" "$(cat "$STUB_LOG")"
  assert_file_not_matches "no command reads below the Fernet repository" "$STUB_LOG" 'fernet-keys/'
  assert_file_not_matches "no command reads below the credential repository" "$STUB_LOG" 'credential-keys/'
}

@test "collect writes no password, token or key content" {
  fake_root
  # Three names caught by a suffix only, three by the name list only, a
  # secret argument of [cache] backend_argument, and directives in no list
  # whose names end in Password, SharedKeys or BearerToken, one of them
  # continued on the next line.
  printf '%s\n' "[example]" "client_secret = $LDAP_PW-secret" "key_passphrase = $LDAP_PW-passphrase" \
    "[security_compliance]" "invalid_password_hash_secret_key = $LDAP_PW-hash-key" \
    "[DEFAULT]" "admin_token = $LDAP_PW-admin-token" "[profiler]" "hmac_keys = $LDAP_PW-hmac" \
    "[cache]" "memcache_secret_key = $LDAP_PW-memcache" "backend_argument = password:$LDAP_PW-redis" \
    "backend_argument = db:0" >>"$STUB_ROOT/etc/keystone/keystone.conf"
  printf '%s\n' "OIDCCryptoPassphrase \"$LDAP_PW-oidc\"" "OIDCClientSecret $LDAP_PW-client" \
    "OIDCRedisCachePassword $LDAP_PW-redis" "OIDCOAuthVerifySharedKeys plain##$LDAP_PW-shared" \
    "OIDCOAuthIntrospectionClientAuthBearerToken \\" "    $LDAP_PW-bearer" \
    "OIDCOutgoingProxy proxy.example:3128 user:$LDAP_PW-proxy" "OIDCScope \"openid email\"" >"$TMP_DIR/httpd.conf"
  start_api
  api_env
  collect "$TMP_DIR/bundle" --httpd-conf "$TMP_DIR/httpd.conf"
  assert_eq "collect exits 0" "0" "$RC"
  local secret
  for secret in "$DB_PW" "$RABBIT_PW" "$LDAP_PW" "$ADMIN_PW" "$TOKEN" "$KEY_CONTENT"; do
    if grep -rlF -e "$secret" "$TMP_DIR/bundle"; then
      fail "the bundle holds the secret $secret"
    fi
    assert_not_contains "the output holds no secret" "$OUT" "$secret"
  done
  assert_eq "facts.json lists every redaction" \
    'keystone.conf DEFAULT transport_url|keystone.conf database connection|keystone.conf example client_secret|keystone.conf example key_passphrase|keystone.conf security_compliance invalid_password_hash_secret_key|keystone.conf DEFAULT admin_token|keystone.conf profiler hmac_keys|keystone.conf cache memcache_secret_key|keystone.conf cache backend_argument|domains/keystone.corp.conf ldap password|httpd-keystone.conf None OIDCCryptoPassphrase|httpd-keystone.conf None OIDCClientSecret|httpd-keystone.conf None OIDCRedisCachePassword|httpd-keystone.conf None OIDCOAuthVerifySharedKeys|httpd-keystone.conf None OIDCOAuthIntrospectionClientAuthBearerToken|httpd-keystone.conf None OIDCOutgoingProxy' \
    "$(json_field "$TMP_DIR/bundle/facts.json" '"|".join("%s %s %s" % (r["file"], r["section"], r["key"]) for r in d["redacted"])' | tr -d '"')"
  assert_file_contains_fixed "the user of the database URL stays" "$TMP_DIR/bundle/keystone.conf" \
    "connection = mysql+pymysql://keystone:<redacted>@mariadb.example:3306/keystone"
  assert_file_contains_fixed "both hosts of transport_url keep their user" "$TMP_DIR/bundle/keystone.conf" \
    "transport_url = rabbit://openstack:<redacted>@rabbit-0.example:5672,openstack:<redacted>@rabbit-1.example:5672//"
  assert_file_contains_fixed "the argname of a secret backend argument stays" "$TMP_DIR/bundle/keystone.conf" \
    "backend_argument = password:<redacted>"
  assert_file_contains_fixed "another backend argument stays" "$TMP_DIR/bundle/keystone.conf" \
    "backend_argument = db:0"
  assert_file_contains_fixed "the bind DN stays" "$TMP_DIR/bundle/domains/keystone.corp.conf" \
    "user = cn=admin,dc=example,dc=org"
  assert_file_contains_fixed "the continued directive is one line" "$TMP_DIR/bundle/httpd-keystone.conf" \
    "OIDCOAuthIntrospectionClientAuthBearerToken <redacted>"
  assert_file_contains_fixed "the scope directive stays" "$TMP_DIR/bundle/httpd-keystone.conf" \
    'OIDCScope "openid email"'
}

@test "collect redacts a URL password with @, a slash, a comma or a blank, and every host of a transport_url across lines" {
  fake_root
  printf '%s\n' "[DEFAULT]" "transport_url = rabbit://openstack:head@$RABBIT_PW@rabbit-0.example:5672," \
    "    openstack:$RABBIT_PW-2@rabbit-1.example:5672//" "[database]" \
    "connection = mysql+pymysql://keystone:a/b, $DB_PW@mariadb.example:3306/keystone" \
    "[oslo_messaging_notifications]" "transport_url = rabbit://openstack:head@ $RABBIT_PW@rabbit-0.example:5672//" \
    >"$STUB_ROOT/etc/keystone/keystone.conf"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 0" "0" "$RC"
  local secret
  for secret in "$DB_PW" "$RABBIT_PW"; do
    if grep -rlF -e "$secret" "$TMP_DIR/bundle"; then
      fail "the bundle holds the secret $secret"
    fi
  done
  assert_file_contains_fixed "the first host keeps its user and host" "$TMP_DIR/bundle/keystone.conf" \
    "transport_url = rabbit://openstack:<redacted>@rabbit-0.example:5672,"
  assert_file_contains_fixed "the continuation line keeps its user and host" "$TMP_DIR/bundle/keystone.conf" \
    "    openstack:<redacted>@rabbit-1.example:5672//"
  assert_file_contains_fixed "the database URL keeps its user and host" "$TMP_DIR/bundle/keystone.conf" \
    "connection = mysql+pymysql://keystone:<redacted>@mariadb.example:3306/keystone"
  assert_file_contains_fixed "a blank after an inner @ keeps the user and host" "$TMP_DIR/bundle/keystone.conf" \
    "transport_url = rabbit://openstack:<redacted>@rabbit-0.example:5672//"
}

@test "collect redacts a secret directive name that Apache reads across a continuation or from quotes" {
  fake_root
  # A backslash right after the name, a name split by a continuation, a
  # quoted name, and an escaped backslash, which continues no line.
  printf '%s\n' 'OIDCClientSecret\' "    $LDAP_PW-tight" 'OIDCCryptoPass\' "phrase $LDAP_PW-split" \
    'OIDCOAuthVerifyShared\' 'Keys \' "    plain##$LDAP_PW-twice" "\"OIDCClientSecret\" $LDAP_PW-quoted" \
    "  'OIDCRedisCachePassword' $LDAP_PW-single" "OIDCClientSecret $LDAP_PW-escaped\\\\" \
    'OIDCScope "openid email"' >"$TMP_DIR/httpd.conf"
  collect "$TMP_DIR/bundle" --skip-api --httpd-conf "$TMP_DIR/httpd.conf"
  assert_eq "collect exits 0" "0" "$RC"
  if grep -F -e "$LDAP_PW" "$TMP_DIR/bundle/httpd-keystone.conf"; then
    fail "the bundle's httpd-keystone.conf holds the secret $LDAP_PW"
  fi
  assert_eq "each directive is one line, and the scope after the escaped backslash stays" \
    "OIDCClientSecret <redacted>
OIDCCryptoPassphrase <redacted>
OIDCOAuthVerifySharedKeys <redacted>
OIDCClientSecret <redacted>
  OIDCRedisCachePassword <redacted>
OIDCClientSecret <redacted>
OIDCScope \"openid email\"" "$(cat "$TMP_DIR/bundle/httpd-keystone.conf")"
  assert_eq "facts.json lists each redacted name once" \
    "OIDCClientSecret|OIDCCryptoPassphrase|OIDCOAuthVerifySharedKeys|OIDCRedisCachePassword" \
    "$(json_field "$TMP_DIR/bundle/facts.json" '"|".join(r["key"] for r in d["redacted"] if r["file"] == "httpd-keystone.conf")' | tr -d '"')"
}

@test "collect without a policy file, a domains directory and a credential repository" {
  fake_root
  rm -r "$STUB_ROOT/etc/keystone/policy.yaml" "$STUB_ROOT/etc/keystone/domains" \
    "$STUB_ROOT/etc/keystone/credential-keys"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 0" "0" "$RC"
  assert_eq "policy_file is null" "null" "$(json_field "$TMP_DIR/bundle/facts.json" 'd["policy_file"]')"
  assert_eq "credential.key_files is empty" "[]" \
    "$(json_field "$TMP_DIR/bundle/facts.json" 'd["credential"]["key_files"]')"
  if [ -e "$TMP_DIR/bundle/domains" ]; then
    fail "collect wrote domains/ without a domain file"
  fi
  assert_file_contains_fixed "both default policy files were tried" "$STUB_LOG" "cat /etc/keystone/policy.json"
}

@test "collect reads the policy file and the repositories keystone.conf names" {
  fake_root
  mv "$STUB_ROOT/etc/keystone/policy.yaml" "$STUB_ROOT/etc/keystone/custom.json"
  mv "$STUB_ROOT/etc/keystone/fernet-keys" "$STUB_ROOT/etc/keystone/tokens"
  printf '%s\n' "[oslo_policy]" "policy_file = custom.json" "[fernet_tokens]" \
    "key_repository = /etc/keystone/tokens" >>"$STUB_ROOT/etc/keystone/keystone.conf"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 0" "0" "$RC"
  assert_eq "a .json policy file is kept as policy.json" '"policy.json"' \
    "$(json_field "$TMP_DIR/bundle/facts.json" 'd["policy_file"]')"
  assert_eq "the Fernet repository of keystone.conf" '"/etc/keystone/tokens"' \
    "$(json_field "$TMP_DIR/bundle/facts.json" 'd["fernet"]["repository"]')"
  assert_file_contains_fixed "the relative policy file resolves under /etc/keystone" "$STUB_LOG" \
    "cat /etc/keystone/custom.json"
}

@test "an empty keystone.conf exits 1 and leaves no bundle" {
  fake_root
  : >"$STUB_ROOT/etc/keystone/keystone.conf"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 1" "1" "$RC"
  assert_contains "the reason names the file" "$OUT" "ERROR: /etc/keystone/keystone.conf is empty"
  if [ -e "$TMP_DIR/bundle" ]; then
    fail "a failed collect left $TMP_DIR/bundle"
  fi
  assert_eq "no temporary directory is left" "" "$(find "$TMP_DIR" -maxdepth 1 -name '.keystone-preflight-*')"
}

@test "a missing Fernet repository and a keystone.conf collect cannot parse exit 1" {
  fake_root
  rm -r "$STUB_ROOT/etc/keystone/fernet-keys"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "a missing Fernet repository exits 1" "1" "$RC"
  assert_contains "the reason names the command" "$OUT" "ERROR: ls -1 /etc/keystone/fernet-keys exited"

  fake_root
  printf '%s\n' "[token]" "this line holds $DB_PW" >"$STUB_ROOT/etc/keystone/keystone.conf"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "an unparsable keystone.conf exits 1" "1" "$RC"
  assert_contains "the reason names the line" "$OUT" "/etc/keystone/keystone.conf line 2:"
  assert_not_contains "the reason does not quote the line" "$OUT" "$DB_PW"
}

@test "a prefix whose program does not exist exits 2" {
  fake_root
  tool collect --exec "$TMP_DIR/no-such-engine exec -i keystone" --out "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 2" "2" "$RC"
  assert_contains "the reason names the program" "$OUT" "ERROR: cannot run $TMP_DIR/no-such-engine"
  tool collect --exec "docker exec 'keystone" --out "$TMP_DIR/bundle" --skip-api
  assert_eq "an unbalanced quote exits 2" "2" "$RC"
  assert_contains "the reason names --exec" "$OUT" "ERROR: --exec cannot be split"
}

@test "a schema error exits 1 with the line of the schema program and leaves no bundle" {
  fake_root
  export STUB_SCHEMA_ERROR="ERROR: OperationalError: (2003, \"Can't connect to MySQL server on 'mariadb.example'\")"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 1" "1" "$RC"
  assert_contains "the line is printed" "$OUT" "$STUB_SCHEMA_ERROR"
  assert_contains "collect names the schema program" "$OUT" "ERROR: the schema program (/stub/python3 -) exited 1"
  if [ -e "$TMP_DIR/bundle" ]; then
    fail "a failed collect left $TMP_DIR/bundle"
  fi
}

@test "a prefix without stdin and a keystone-manage that is no Python script exit 1" {
  fake_root
  export STUB_ALEMBIC=""
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "no result exits 1" "1" "$RC"
  assert_contains "the reason names -i" "$OUT" "does the --exec prefix pass stdin (-i)?"

  export STUB_ALEMBIC='["742c857f1dfb", "c88cdce8f248"]' STUB_SHEBANG="ELF binary"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "a binary keystone-manage exits 1" "1" "$RC"
  assert_contains "the reason quotes the first line" "$OUT" \
    "ERROR: keystone-manage is not a Python script: ELF binary"
}

@test "the schema program prints the alembic versions and hides the URL and the password" {
  fake_root
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 0" "0" "$RC"
  mkdir -p "$TMP_DIR/fake/sqlalchemy"
  cat >"$TMP_DIR/fake/sqlalchemy/__init__.py" <<'PY'
import os


class OperationalError(Exception):
    pass


def text(sql):
    return sql


def create_engine(url):
    if os.environ.get("FAKE_FAIL"):
        raise OperationalError("(pymysql.err.OperationalError) cannot reach %s with %s\nsecond line" % (url, url.split(":")[2].split("@")[0]))
    return Engine()


class Engine:
    def connect(self):
        return Connection()


class Connection:
    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def execute(self, sql):
        assert sql == "SELECT version_num FROM alembic_version"
        return self

    def fetchall(self):
        return [("c88cdce8f248",), ("742c857f1dfb",)]
PY
  sed "s|/etc/keystone/keystone.conf|$STUB_ROOT/etc/keystone/keystone.conf|" "$TMP_DIR/program.py" >"$TMP_DIR/run.py"
  local out rc=0
  out="$(PYTHONPATH="$TMP_DIR/fake" python3 "$TMP_DIR/run.py" 2>&1)" || rc=$?
  assert_eq "the program exits 0" "0" "$rc"
  assert_eq "the program prints the sorted versions" '["742c857f1dfb", "c88cdce8f248"]' "$out"

  rc=0
  out="$(FAKE_FAIL=1 PYTHONPATH="$TMP_DIR/fake" python3 "$TMP_DIR/run.py" 2>&1)" || rc=$?
  assert_eq "an error exits 1" "1" "$rc"
  assert_eq "one ERROR line without the URL and the password" \
    "ERROR: OperationalError: (pymysql.err.OperationalError) cannot reach <url> with <redacted>" "$out"

  rc=0
  out="$(PYTHONPATH="$TMP_DIR/no-such-dir" python3 -I "$TMP_DIR/run.py" 2>&1)" || rc=$?
  assert_eq "a missing sqlalchemy exits 1" "1" "$rc"
  assert_starts_with "the import error is the line" "$out" "ERROR: ModuleNotFoundError: "
}

@test "an out directory that holds a file exits 2 and keeps the file" {
  fake_root
  mkdir -p "$TMP_DIR/bundle"
  printf 'keep me\n' >"$TMP_DIR/bundle/notes.txt"
  collect "$TMP_DIR/bundle" --skip-api
  assert_eq "collect exits 2" "2" "$RC"
  assert_contains "the reason names the directory" "$OUT" "$TMP_DIR/bundle exists and is not an empty directory"
  assert_eq "the file is unchanged" "keep me" "$(cat "$TMP_DIR/bundle/notes.txt")"
  assert_file_not_exists "$STUB_LOG"

  mkdir -p "$TMP_DIR/empty"
  collect "$TMP_DIR/empty" --skip-api
  assert_eq "an empty directory is accepted" "0" "$RC"
}

@test "collect without OS_AUTH_URL exits 2 before any command runs" {
  fake_root
  collect "$TMP_DIR/bundle"
  assert_eq "collect exits 2" "2" "$RC"
  assert_contains "the reason names the variable and --skip-api" "$OUT" \
    "ERROR: OS_AUTH_URL is not set; set it or pass --skip-api"
  assert_file_not_exists "$STUB_LOG"
}

@test "collect records the catalog, the domains and the admin identity" {
  fake_root
  start_api
  api_env
  collect "$TMP_DIR/bundle"
  assert_eq "collect exits 0" "0" "$RC"
  local api="$TMP_DIR/bundle/api.json"
  assert_eq "the services" '["keystone", "keystone-legacy", "nova"]' "$(json_field "$api" '[s["name"] for s in d["services"]]')"
  assert_eq "the endpoints" '["e1", "e2", "e3"]' "$(json_field "$api" '[e["id"] for e in d["endpoints"]]')"
  assert_eq "the regions" '["RegionOne", "RegionTwo"]' "$(json_field "$api" '[r["id"] for r in d["regions"]]')"
  assert_eq "the admin user" '{"domain": "Default", "id": "u1", "name": "admin"}' \
    "$(json_field "$api" 'dict(sorted(d["admin"]["user"].items()))')"
  assert_eq "the admin project" '["admin", "Default"]' \
    "$(json_field "$api" '[d["admin"]["project"]["name"], d["admin"]["project"]["domain"]]')"
  assert_eq "the project roles" '["admin", "member"]' "$(json_field "$api" 'd["admin"]["roles"]')"
  assert_eq "the system roles" '["admin"]' "$(json_field "$api" 'd["admin"]["system_roles"]')"
  assert_eq "the protocols of the identity provider" '["openid"]' \
    "$(json_field "$api" '[p["id"] for p in d["protocols"]["keycloak"]]')"
  assert_eq "the truncated mapping list is an error" '[{"list": "mappings", "truncated": true}]' \
    "$(json_field "$api" 'd["errors"]')"
  assert_file_contains_fixed "/v3 is appended to OS_AUTH_URL" "$TMP_DIR/requests.log" "POST /v3/auth/tokens"
  if grep -rlF -e "$TOKEN" "$TMP_DIR/bundle"; then
    fail "the bundle holds the token"
  fi
}

@test "a closed port and a wrong password exit 1" {
  fake_root
  local port
  port="$(closed_port)"
  OS_AUTH_URL="http://127.0.0.1:$port/v3" OS_USERNAME=admin OS_PASSWORD="$ADMIN_PW" OS_PROJECT_NAME=admin \
    collect "$TMP_DIR/bundle"
  assert_eq "a closed port exits 1" "1" "$RC"
  assert_contains "the reason names the request" "$OUT" "ERROR: POST http://127.0.0.1:$port/v3/auth/tokens: "
  assert_file_not_exists "$TMP_DIR/bundle/facts.json"

  start_api
  OS_AUTH_URL="$KEYSTONE/v3/" OS_USERNAME=admin OS_PASSWORD="wrong" OS_PROJECT_NAME=admin \
    collect "$TMP_DIR/bundle"
  assert_eq "a 401 exits 1" "1" "$RC"
  assert_contains "the reason names the user" "$OUT" \
    "ERROR: POST $KEYSTONE/v3/auth/tokens: authentication failed for user admin"
  assert_not_contains "the password is not printed" "$OUT" "wrong"
}

@test "a 403 on the identity providers is an error entry, not a failure" {
  fake_root
  start_api STUB_IDP_STATUS=403
  api_env
  collect "$TMP_DIR/bundle"
  assert_eq "collect exits 0" "0" "$RC"
  assert_eq "errors names the list and the status" \
    '[{"list": "identity_providers", "status": 403}, {"list": "mappings", "truncated": true}]' \
    "$(json_field "$TMP_DIR/bundle/api.json" 'd["errors"]')"
  assert_eq "no protocol is read" "{}" "$(json_field "$TMP_DIR/bundle/api.json" 'd["protocols"]')"
}

# ---------------------------------------------------------------------------
# report: release, schema and the configuration options
# ---------------------------------------------------------------------------

@test "the script parses as Python 3.9" {
  run python3 -I -c 'import ast, sys; ast.parse(open(sys.argv[1]).read(), feature_version=(3, 9))' "$TOOL"
  assert_eq "ast.parse with feature_version 3.9 passes: $output" "0" "$status"
}
