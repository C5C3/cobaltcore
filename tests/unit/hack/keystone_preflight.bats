#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/keystone-preflight.py, the preflight of the Keystone takeover:
#   1. collect, through a stub --exec prefix that serves a fake container root
#      and a stub identity API on 127.0.0.1: the bundle files and facts.json,
#      the exact commands it runs, no password, token or key content in the
#      bundle, the optional files, the schema program (which hides the
#      database URL and its password), and each failure: an empty
#      keystone.conf, a prefix that cannot run, a schema error, an --out that
#      holds a file, a missing OS_AUTH_URL, a closed port, a 401 and a 403.
#   2. report, on hand-written bundles: the release and schema stops, the
#      rules of the configuration options, the policy file, the Fernet
#      rotation, the credential keys, the identity backends, several bundles,
#      the output files and their text sections, and each input error.
#   3. tables and the three checks that keep its tables in step with the
#      operators and releases/, each of which fails after a one-line change
#      of its source.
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
kolla_conf() {
  cat <<'EOF'
[DEFAULT]
debug = False
log_file = /var/log/kolla/keystone/keystone.log

[oslo_middleware]
enable_proxy_headers_parsing = true

[database]
connection = mysql+pymysql://keystone:<redacted>@mariadb.example:3306/keystone
connection_recycle_time = 10
max_pool_size = 1
max_retries = -1

[token]
revoke_by_id = false
provider = fernet
expiration = 86400
allow_expired_window = 172800

[fernet_tokens]
max_active_keys = 3

[cache]
backend = oslo_cache.memcache_pool
enabled = true
memcache_servers = memcached-0.example:11211,memcached-1.example:11211

[oslo_messaging_notifications]
driver = noop
EOF
}

# bundle <dir> — a bundle of a Keystone 29.1.1 at both heads of 2026.1 with
# keystone.conf from stdin, three credential keys and a minimal api.json.
bundle() {
  mkdir -p "$1"
  cat >"$1/keystone.conf"
  python3 -I - "$1" <<'PY'
import json
import os
import sys

path = sys.argv[1]
facts = {"version": 1, "name": os.path.basename(path), "keystone_version": "29.1.1",
         "alembic_versions": ["742c857f1dfb", "c88cdce8f248"],
         "fernet": {"repository": "/etc/keystone/fernet-keys", "key_files": ["0", "1"]},
         "credential": {"repository": "/etc/keystone/credential-keys", "key_files": ["0", "1", "2"]},
         "policy_file": None,
         "redacted": [{"file": "keystone.conf", "section": "database", "key": "connection"}]}
api = {"auth_url": "http://keystone.example:5000/v3",
       "admin": {"user": {"id": "u1", "name": "admin", "domain": "Default"},
                 "project": {"id": "p1", "name": "admin", "domain": "Default"},
                 "roles": ["admin"], "system_roles": ["admin"], "role_assignments": []},
       "services": [{"id": "s1", "name": "keystone", "type": "identity"}],
       "endpoints": [{"service_id": "s1", "region_id": "RegionOne", "interface": "public",
                      "url": "http://keystone.example:5000"}],
       "regions": [{"id": "RegionOne"}], "domains": [{"id": "default", "name": "Default"}],
       "identity_providers": [], "protocols": {}, "mappings": [], "errors": []}
for name, data in (("facts.json", facts), ("api.json", api)):
    with open(os.path.join(path, name), "w") as fh:
        json.dump(data, fh)
PY
}

# edit_json <file> <python statements over d> — change a JSON file in place.
edit_json() {
  python3 -I -c 'import json, sys; d = json.load(open(sys.argv[1])); exec(sys.argv[2]); json.dump(d, open(sys.argv[1], "w"))' "$1" "$2"
}

# report_bundle <release> <bundle...> — run report with --out "$TMP_DIR/out".
report_bundle() {
  local release="$1"
  shift
  tool report --release "$release" --out "$TMP_DIR/out" "$@"
}

# crontab_lines <dir> <line...> — write fernet-crontab into a bundle.
crontab_lines() {
  local dir="$1"
  shift
  printf '%s\n' "$@" >"$dir/fernet-crontab"
}

# ---------------------------------------------------------------------------
# collect
# ---------------------------------------------------------------------------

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

@test "report on a Kolla-Ansible Keystone of 2026.1 is ok" {
  kolla_conf | bundle "$TMP_DIR/b"
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_eq "report exits 0" "0" "$RC"
  assert_contains "the result" "$OUT" "RESULT: ok (3 mapped, 1 unmapped)"
  assert_contains "the token lifetime is mapped" "$OUT" \
    "MAPPED token.expiration: an option of Keystone 2026.1 -> spec.services.keystone.extraConfig.token.expiration = 86400"
  assert_contains "enforce_new_defaults is equal by default" "$OUT" \
    "EQUAL oslo_policy.enforce_new_defaults: true (Keystone's default)"
  assert_contains "the database names host, port and database" "$OUT" \
    "NOT-CARRIED database.connection: database keystone on mariadb.example:3306;"
  assert_contains "the cache names the servers" "$OUT" \
    "NOT-CARRIED cache.memcache_servers: servers memcached-0.example:11211,memcached-1.example:11211;"
  assert_eq "the sections in order" \
    "Release,Schema,Catalog,Admin identity,Fernet keys,Credential keys,Configuration,Policy,Identity backends" \
    "$(grep -xE 'Release|Schema|Catalog|Admin identity|Fernet keys|Credential keys|Configuration|Policy|Identity backends' <<<"$OUT" | paste -sd, -)"
  assert_eq "report.json holds the result" '{"mapped": 3, "stops": 0, "unmapped": 1, "verdict": "ok"}' \
    "$(json_field "$TMP_DIR/out/report.json" 'd["result"]')"
  assert_file_exists "$TMP_DIR/out/controlplane-fragment.yaml"
  assert_file_not_exists "$TMP_DIR/out/policy-configmap.yaml"
}

@test "report against another release stops and writes report.json only" {
  kolla_conf | bundle "$TMP_DIR/b"
  report_bundle 2026.2 "$TMP_DIR/b"
  assert_eq "report exits 1" "1" "$RC"
  assert_contains "the release differs" "$OUT" \
    "STOP release.differs: Keystone 29.1.1 is release 2026.1, and the ControlPlane would run 2026.2"
  assert_contains "the result counts the stop" "$OUT" "RESULT: stop (1 stops)"
  assert_eq "report.json holds the stop" '"stop"' "$(json_field "$TMP_DIR/out/report.json" 'd["result"]["verdict"]')"
  assert_file_not_exists "$TMP_DIR/out/controlplane-fragment.yaml"

  edit_json "$TMP_DIR/b/facts.json" 'd["keystone_version"] = "31.0.0"'
  tool report --release 2026.2 "$TMP_DIR/b"
  assert_contains "a major without a row is unknown" "$OUT" "is release unknown"
}

@test "report stops on another revision and on an empty alembic_version" {
  kolla_conf | bundle "$TMP_DIR/b"
  edit_json "$TMP_DIR/b/facts.json" 'd["alembic_versions"] = ["742c857f1dfb", "0123456789ab"]'
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_eq "another revision exits 1" "1" "$RC"
  assert_contains "the schema differs" "$OUT" "STOP schema.differs: alembic_version holds 0123456789ab, 742c857f1dfb"
  edit_json "$TMP_DIR/b/facts.json" 'd["alembic_versions"] = []'
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_eq "an empty list exits 1" "1" "$RC"
  assert_contains "the schema differs" "$OUT" "STOP schema.differs: alembic_version holds nothing"
}

@test "an explicit false of a policy switch is mapped with the warning, or unmapped without the option" {
  { kolla_conf; printf '%s\n' "[oslo_policy]" "enforce_new_defaults = False"; } | bundle "$TMP_DIR/b"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_contains "the switch is mapped with the existing value and the note" "$OUT" \
    "MAPPED oslo_policy.enforce_new_defaults: False (explicit), CobaltCore OpenStack renders true; admission answers this override of an operator-owned key with a warning -> spec.services.keystone.extraConfig.oslo_policy.enforce_new_defaults = False"

  { kolla_conf; printf '%s\n' "[oslo_policy]" "enforce_scope = false"; } | bundle "$TMP_DIR/c"
  edit_json "$TMP_DIR/c/facts.json" 'd["keystone_version"] = "30.0.0"'
  tool report --release 2026.2 "$TMP_DIR/c"
  assert_eq "report exits 0" "0" "$RC"
  assert_contains "enforce_scope is no option of 2026.2" "$OUT" \
    "UNMAPPED oslo_policy.enforce_scope: false (explicit); Keystone 2026.2 has no option [oslo_policy] enforce_scope"
  kolla_conf | bundle "$TMP_DIR/e"
  edit_json "$TMP_DIR/e/facts.json" 'd["keystone_version"] = "30.0.0"'
  tool report --release 2026.2 "$TMP_DIR/e"
  assert_contains "an absent option of no release is equal" "$OUT" \
    "EQUAL oslo_policy.enforce_scope: absent; Keystone 2026.2 has no option [oslo_policy] enforce_scope, and CobaltCore OpenStack renders none"
  { kolla_conf; printf '%s\n' "[oslo_policy]" "enforce_scope = TRUE"; } | bundle "$TMP_DIR/d"
  tool report --release 2026.1 "$TMP_DIR/d"
  assert_contains "booleans compare without case" "$OUT" "EQUAL oslo_policy.enforce_scope: TRUE (explicit)"
}

@test "five active Fernet keys are unmapped, a missing cache switch is mapped" {
  kolla_conf | sed -e 's/^max_active_keys = 3/max_active_keys = 5/' -e '/^enabled = true/d' | bundle "$TMP_DIR/b"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_contains "max_active_keys is unmapped" "$OUT" "UNMAPPED fernet_tokens.max_active_keys: 5 (explicit)"
  assert_contains "the cache switch takes Keystone's default" "$OUT" \
    "MAPPED cache.enabled: false (Keystone's default), CobaltCore OpenStack renders true -> spec.services.keystone.extraConfig.cache.enabled = false"
}

@test "a redacted value, a deprecated option and an unknown section are unmapped" {
  { kolla_conf; printf '%s\n' "[profiler]" "hmac_keys = <redacted>" "[token]" "revocation_cache_time = 60" \
    "[nonsense]" "x = 1"; } | bundle "$TMP_DIR/b"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_contains "the redacted value" "$OUT" \
    "UNMAPPED profiler.hmac_keys: collect redacted the value, and extraConfig is rendered into a ConfigMap"
  assert_contains "the deprecated option names the new one" "$OUT" \
    "UNMAPPED token.revocation_cache_time: 60; deprecated, Keystone 2026.1 reads it as [revoke] cache_time"
  assert_contains "the unknown option" "$OUT" "UNMAPPED nonsense.x: 1; not an option of Keystone 2026.1"
  assert_contains "three more unmapped" "$OUT" "RESULT: ok (3 mapped, 4 unmapped)"
}

@test "notifications are unmapped with a driver and not carried with noop" {
  kolla_conf | sed 's/^driver = noop/driver = messagingv2/' | bundle "$TMP_DIR/b"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_eq "one unmapped line names the driver" "1" "$(grep -c '^UNMAPPED .*messagingv2' <<<"$OUT")"
  assert_contains "the driver line" "$OUT" \
    "UNMAPPED oslo_messaging_notifications.driver: Keystone sends notifications with driver messagingv2 to the topics notifications;"
  kolla_conf | bundle "$TMP_DIR/c"
  tool report --release 2026.1 "$TMP_DIR/c"
  assert_contains "noop is not carried" "$OUT" "NOT-CARRIED oslo_messaging_notifications.driver: noop;"
}

@test "every key of keystone.conf has one finding, and the COMPARE rows it lacks have one more" {
  { kolla_conf; printf '%s\n' "[federation]" "trusted_dashboard = https://a.example/auth/websso/" \
    "trusted_dashboard = https://b.example/auth/websso/" "[auth]" "methods = password,token,openid" \
    "[openid]" "remote_id_attribute = HTTP_OIDC_ISS" "[federation]" "remote_id_attribute = HTTP_OIDC_ISS" \
    "[resource]" "list_limit = 100" "list_limit = 200"; } | bundle "$TMP_DIR/b"
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_eq "report exits 0" "0" "$RC"
  local want
  want="$(python3 -I -c '
import re, sys
section, keys = None, []
for line in sys.stdin:
    line = line.strip()
    if line.startswith("["):
        section = line[1:-1]
    elif "=" in line and (section, line.split("=")[0].strip()) not in keys:
        keys.append((section, line.split("=")[0].strip()))
keys += [("oslo_policy", "enforce_new_defaults"), ("oslo_policy", "enforce_scope"), ("identity", "default_domain_id")]
print(" ".join(sorted("%s.%s" % k for k in keys)))' <"$TMP_DIR/b/keystone.conf")"
  assert_eq "one finding per key and per absent COMPARE row" "$want" \
    "$(json_field "$TMP_DIR/out/report.json" '" ".join(sorted(f["id"] for f in d["findings"] if f["source"] == "keystone.conf"))' | tr -d '"')"
  assert_contains "the repeated origins are one finding" "$OUT" \
    "UNMAPPED federation.trusted_dashboard: 2 origin(s): https://a.example/auth/websso/, https://b.example/auth/websso/;"
  assert_contains "a repeated option of the catalog is unmapped" "$OUT" \
    "UNMAPPED resource.list_limit: set 2 times (100, 200); extraConfig takes one value per key"
  assert_contains "the auth methods are mapped with the note" "$OUT" \
    "MAPPED auth.methods: the auth methods as written; admission answers this override of an operator-owned key with a warning -> spec.services.keystone.extraConfig.auth.methods = password,token,openid"
  assert_contains "the OIDC attribute goes to the identity backend" "$OUT" \
    "MAPPED openid.remote_id_attribute: the attribute of every OIDC backend -> KeystoneIdentityBackend:spec.oidc.remoteIDAttribute = HTTP_OIDC_ISS"
  assert_contains "the federation attribute is not carried" "$OUT" "NOT-CARRIED federation.remote_id_attribute:"
}

@test "a value that spans several lines is unmapped and stays out of the fragment" {
  { kolla_conf; printf '%s\n' "[security_compliance]" "password_regex_description = first line" "    second line"; } |
    bundle "$TMP_DIR/b"
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_eq "report exits 0" "0" "$RC"
  assert_contains "the unmapped line" "$OUT" \
    'UNMAPPED security_compliance.password_regex_description: first line\nsecond line; the value spans several lines'
  assert_not_contains "the fragment lacks it" "$(cat "$TMP_DIR/out/controlplane-fragment.yaml")" "password_regex_description"

  printf '%s\n' "[token]" "    expiration = 1" | bundle "$TMP_DIR/c"
  tool report --release 2026.1 "$TMP_DIR/c"
  assert_eq "a continuation line without an option exits 2" "2" "$RC"
  assert_contains "the reason names the line" "$OUT" \
    "ERROR: $TMP_DIR/c/keystone.conf line 2: a continuation line without an option"
}

# ---------------------------------------------------------------------------
# report: Fernet and credential keys, the policy file
# ---------------------------------------------------------------------------

@test "the Fernet rotation of each crontab shape" {
  kolla_conf | bundle "$TMP_DIR/b"
  crontab_lines "$TMP_DIR/b" "0 0 * * 0 /usr/bin/fernet-rotate.sh"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_contains "a weekly run is 168h" "$OUT" \
    "MAPPED fernet.rotation: the existing Keystone rotates every 604800 s -> spec.services.keystone.rotationInterval = 168h"

  crontab_lines "$TMP_DIR/b" "# keystone fernet rotation" "0 0 * * 0 /usr/bin/fernet-rotate.sh" \
    "0 12 * * 3 /usr/bin/fernet-rotate.sh"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_contains "Kolla-Ansible's default is 168h with a note" "$OUT" \
    "MAPPED fernet.rotation: the existing Keystone rotates every 302400 s; the ControlPlane rotates every 604800 s, and rotating less often never invalidates a token -> spec.services.keystone.rotationInterval = 168h"

  kolla_conf | sed 's/^expiration = 86400/expiration = 604800/' | bundle "$TMP_DIR/c"
  crontab_lines "$TMP_DIR/c" "0 0 * * 0 /usr/bin/fernet-rotate.sh"
  tool report --release 2026.1 "$TMP_DIR/c"
  assert_contains "a long lifetime still maps 168h" "$OUT" "-> spec.services.keystone.rotationInterval = 168h"
  assert_contains "and needs more keys" "$OUT" \
    "UNMAPPED fernet.max-active-keys-needed: a token lives 604800 s and stays valid 172800 s after it expires, so rotation every 604800 s needs max_active_keys 4"

  kolla_conf | sed 's/^expiration = 86400/expiration = 3600/; s/^allow_expired_window = 172800/allow_expired_window = 3600/' |
    bundle "$TMP_DIR/d"
  crontab_lines "$TMP_DIR/d" "15 3 * * * /usr/bin/fernet-rotate.sh"
  tool report --release 2026.1 "$TMP_DIR/d"
  assert_contains "a daily run with a short lifetime is 24h" "$OUT" \
    "MAPPED fernet.rotation: the existing Keystone rotates every 86400 s -> spec.services.keystone.rotationInterval = 24h"

  kolla_conf | bundle "$TMP_DIR/e"
  tool report --release 2026.1 "$TMP_DIR/e"
  assert_contains "no crontab is unmapped" "$OUT" \
    "UNMAPPED fernet.rotation: no bundle holds a crontab with a fernet-rotate line"
  crontab_lines "$TMP_DIR/e" "*/5 * * * * /usr/bin/fernet-rotate.sh"
  tool report --release 2026.1 "$TMP_DIR/e"
  assert_contains "another shape is unmapped with the line" "$OUT" \
    "UNMAPPED fernet.rotation: the crontab line '*/5 * * * * /usr/bin/fernet-rotate.sh' has no shape of Kolla-Ansible's generator"
}

@test "the rotation counts the crontab lines of every bundle" {
  kolla_conf | bundle "$TMP_DIR/host-a"
  kolla_conf | bundle "$TMP_DIR/host-b"
  crontab_lines "$TMP_DIR/host-a" "0 0 * * 0 /usr/bin/fernet-rotate.sh"
  crontab_lines "$TMP_DIR/host-b" "0 12 * * 3 /usr/bin/fernet-rotate.sh"
  tool report --release 2026.1 "$TMP_DIR/host-a" "$TMP_DIR/host-b"
  assert_contains "one run on each host is two a week" "$OUT" \
    "MAPPED fernet.rotation: the existing Keystone rotates every 302400 s;"

  crontab_lines "$TMP_DIR/host-b" "5 * * * * /usr/bin/fernet-rotate.sh"
  tool report --release 2026.1 "$TMP_DIR/host-b"
  assert_contains "an hourly run" "$OUT" \
    "MAPPED fernet.rotation: the existing Keystone rotates every 3600 s; the ControlPlane rotates every 604800 s"
}

@test "collect copies the Fernet crontab verbatim, and report reads the rotation from it" {
  fake_root
  printf '%s\n' '0 0 * * 0 /usr/bin/fernet-rotate.sh' '0 12 * * 3 /usr/bin/fernet-rotate.sh' >"$TMP_DIR/crontab"
  start_api
  api_env
  collect "$TMP_DIR/bundle" --fernet-crontab "$TMP_DIR/crontab"
  assert_eq "collect exits 0" "0" "$RC"
  assert_eq "the crontab is verbatim" "$(cat "$TMP_DIR/crontab")" "$(cat "$TMP_DIR/bundle/fernet-crontab")"
  tool report --release 2026.1 "$TMP_DIR/bundle"
  assert_contains "report reads the collected crontab" "$OUT" \
    "MAPPED fernet.rotation: the existing Keystone rotates every 302400 s;"

  rm "$STUB_LOG"
  collect "$TMP_DIR/other" --skip-api --fernet-crontab "$TMP_DIR/no-such-crontab"
  assert_eq "a missing crontab exits 2" "2" "$RC"
  assert_contains "the reason names the file" "$OUT" "ERROR: cannot read $TMP_DIR/no-such-crontab"
  assert_file_not_exists "$STUB_LOG"
}

@test "no credential key file is the null key" {
  kolla_conf | bundle "$TMP_DIR/b"
  edit_json "$TMP_DIR/b/facts.json" 'd["credential"]["key_files"] = []'
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_contains "the text names the null key" "$OUT" "the existing Keystone encrypts credentials with the null key"
  assert_eq "report.json records it" '{"key_files": 0, "null_key": true}' \
    "$(json_field "$TMP_DIR/out/report.json" 'd["credential_keys"]')"
  kolla_conf | bundle "$TMP_DIR/c"
  tool report --release 2026.1 "$TMP_DIR/c"
  assert_not_contains "three key files are no null key" "$OUT" "null key"
}

@test "a policy file with a rule goes into a ConfigMap, one without a rule is equal" {
  kolla_conf | bundle "$TMP_DIR/b"
  edit_json "$TMP_DIR/b/facts.json" 'd["policy_file"] = "policy.yaml"'
  printf '%s\n' '# the operators of the cloud' '"identity:list_users": "role:admin"' >"$TMP_DIR/b/policy.yaml"
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_contains "the policy file is mapped" "$OUT" \
    "-> spec.services.keystone.policyOverrides.configMapRef.name = keystone-preflight-policy"
  assert_eq "the ConfigMap holds the file under policy.yaml" "$(cat "$TMP_DIR/b/policy.yaml")" \
    "$(python3 -I -c 'import json, sys; print(json.loads(open(sys.argv[1]).read().split("policy.yaml: ", 1)[1]), end="")' "$TMP_DIR/out/policy-configmap.yaml")"
  assert_file_contains_fixed "the ConfigMap has the name" "$TMP_DIR/out/policy-configmap.yaml" \
    "  name: keystone-preflight-policy"
  assert_file_contains_fixed "the fragment names the ConfigMap" "$TMP_DIR/out/controlplane-fragment.yaml" \
    'name: "keystone-preflight-policy"'

  printf '%s\n' '# only comments' '' '#"identity:list_users": "role:admin"' >"$TMP_DIR/b/policy.yaml"
  rm -r "$TMP_DIR/out"
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_contains "comments only are equal" "$OUT" "EQUAL policy.file: policy.yaml holds no rule"
  assert_file_not_exists "$TMP_DIR/out/policy-configmap.yaml"

  printf '%s\n' '{' '}' >"$TMP_DIR/b/policy.yaml"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_contains "an empty JSON object is equal" "$OUT" "EQUAL policy.file: policy.yaml holds no rule"

  kolla_conf | bundle "$TMP_DIR/c"
  tool report --release 2026.1 "$TMP_DIR/c"
  assert_contains "no file is equal" "$OUT" "EQUAL policy.file: no policy file"
}

# ---------------------------------------------------------------------------
# report: identity backends
# ---------------------------------------------------------------------------

@test "an LDAP domain file maps to a KeystoneIdentityBackend in Adopt mode" {
  kolla_conf | bundle "$TMP_DIR/b"
  mkdir -p "$TMP_DIR/b/domains"
  printf '%s\n' "[identity]" "driver = ldap" "[ldap]" "url = ldap://ldap.example" "password = <redacted>" \
    "page_size = 500" "[assignment]" "driver = sql" >"$TMP_DIR/b/domains/keystone.corp.conf"
  printf '%s\n' "[identity]" "driver = sql" "[ldap]" "url = ldap://ignored.example" \
    >"$TMP_DIR/b/domains/keystone.legacy.conf"
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_contains "one LDAP backend in Adopt mode" "$OUT" \
    "MAPPED identity.corp.driver: one KeystoneIdentityBackend of type LDAP with domain.name corp and domain.mode Adopt -> KeystoneIdentityBackend:spec.type = LDAP"
  assert_contains "url is a typed field" "$OUT" "-> KeystoneIdentityBackend:spec.ldap.url = ldap://ldap.example"
  assert_contains "the bind password goes to the Secret" "$OUT" \
    "MAPPED identity.corp.password: the Secret key password -> KeystoneIdentityBackend:spec.ldap.bindCredentialsSecretRef"
  assert_contains "page_size is an extra option" "$OUT" \
    "-> KeystoneIdentityBackend:spec.extraOptions.page_size = 500"
  assert_contains "another section is unmapped" "$OUT" "UNMAPPED identity.corp.assignment.driver:"
  assert_eq "the sql domain is one unmapped finding" "1" "$(grep -c '^UNMAPPED identity.legacy' <<<"$OUT")"
  assert_contains "the sql driver" "$OUT" "UNMAPPED identity.legacy.driver: driver sql;"
  assert_not_contains "the fragment holds no backend" "$(cat "$TMP_DIR/out/controlplane-fragment.yaml")" "ldap"
}

@test "an OIDC identity provider maps to the rows of a backend, another protocol is one finding" {
  kolla_conf | bundle "$TMP_DIR/b"
  edit_json "$TMP_DIR/b/api.json" '
d["domains"].append({"id": "d2", "name": "corp"})
d["identity_providers"] = [{"id": "keycloak", "domain_id": "d2", "remote_ids": ["https://kc.example/realms/corp", "https://old.example"]}]
d["protocols"] = {"keycloak": [{"id": "openid", "mapping_id": "m1"}]}
d["mappings"] = [{"id": "m1", "rules": [{}, {}, {}]}]'
  printf '%s\n' 'OIDCClaimPrefix "OIDC-"' 'OIDCClaimDelimiter ";"' 'OIDCResponseType "id_token"' \
    'OIDCScope "openid email profile"' 'OIDCCryptoPassphrase <redacted>' '<Location /v3/auth/OS-FEDERATION/websso/openid>' \
    '    OIDCDiscoverURL https://keystone.example/redirect_uri?iss=x' '</Location>' >"$TMP_DIR/b/httpd-keystone.conf"
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_eq "report exits 0" "0" "$RC"
  assert_contains "the provider name" "$OUT" \
    "MAPPED federation.keycloak.id: one KeystoneIdentityBackend of type OIDC -> KeystoneIdentityBackend:spec.oidc.identityProviderName = keycloak"
  assert_contains "the first remote id is the issuer" "$OUT" \
    "-> KeystoneIdentityBackend:spec.oidc.issuer = https://kc.example/realms/corp"
  assert_contains "the domain name" "$OUT" "-> KeystoneIdentityBackend:spec.domain.name = corp"
  assert_contains "the protocol" "$OUT" "-> KeystoneIdentityBackend:spec.oidc.protocolID = openid"
  assert_contains "the mapping rules are counted" "$OUT" \
    "MAPPED federation.keycloak.mapping: the mapping m1; the rules are not converted -> KeystoneIdentityBackend:spec.mappings = 3 rules"
  assert_contains "the response type" "$OUT" "-> KeystoneIdentityBackend:spec.oidc.responseType = id_token"
  assert_contains "the scopes" "$OUT" "-> KeystoneIdentityBackend:spec.oidc.scopes = openid email profile"
  assert_contains "the claim prefix is not carried" "$OUT" "NOT-CARRIED federation.keycloak.OIDCClaimPrefix:"
  assert_contains "the discover URL is not carried" "$OUT" "NOT-CARRIED federation.keycloak.OIDCDiscoverURL:"
  assert_contains "the claim delimiter is unmapped" "$OUT" "UNMAPPED federation.keycloak.OIDCClaimDelimiter:"
  assert_contains "the client row" "$OUT" \
    "UNMAPPED federation.keycloak.client: spec.oidc.clientID and spec.oidc.clientSecretRef were not collected;"
  assert_not_contains "the fragment holds nothing of it" "$(cat "$TMP_DIR/out/controlplane-fragment.yaml")" "oidc"

  rm "$TMP_DIR/b/httpd-keystone.conf"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_contains "without the Apache file" "$OUT" "UNMAPPED federation.httpd-conf: no bundle holds httpd-keystone.conf"

  edit_json "$TMP_DIR/b/api.json" 'd["protocols"] = {"keycloak": [{"id": "saml2", "mapping_id": "m1"}]}'
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_eq "a saml2 provider is one finding" "1" "$(grep -c 'federation\.' <<<"$OUT")"
  assert_contains "the saml2 finding" "$OUT" "UNMAPPED federation.keycloak.protocol: protocols saml2;"
}

@test "an error of the API record is an unmapped finding" {
  kolla_conf | bundle "$TMP_DIR/b"
  edit_json "$TMP_DIR/b/api.json" 'd["errors"] = [{"list": "identity_providers", "status": 403}]'
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_contains "the list and the status" "$OUT" \
    "UNMAPPED api.identity_providers: collect read the list identity_providers as far as it came (HTTP 403)"
}

# ---------------------------------------------------------------------------
# report: several bundles, output, input errors
# ---------------------------------------------------------------------------

@test "bundles that differ in a value are unmapped, across majors they stop" {
  kolla_conf | bundle "$TMP_DIR/host-a"
  kolla_conf | sed 's/^expiration = 86400/expiration = 43200/' | bundle "$TMP_DIR/host-b"
  edit_json "$TMP_DIR/host-b/api.json" 'd["admin"]["user"]["name"] = "from-b"'
  tool report --release 2026.1 "$TMP_DIR/host-a" "$TMP_DIR/host-b"
  assert_eq "report exits 0" "0" "$RC"
  assert_contains "the difference names both bundles" "$OUT" \
    "UNMAPPED hosts.keystone.conf.token.expiration: host-a: 86400; host-b: 43200; the value of host-a is evaluated"
  assert_contains "the first bundle is evaluated" "$OUT" "token.expiration = 86400"
  assert_contains "the API record of the first bundle with one" "$OUT" "user: admin (domain Default)"

  edit_json "$TMP_DIR/host-b/facts.json" 'd["keystone_version"] = "29.0.0"'
  tool report --release 2026.1 "$TMP_DIR/host-a" "$TMP_DIR/host-b"
  assert_contains "a version below the major is unmapped" "$OUT" "UNMAPPED hosts.keystone-version:"

  edit_json "$TMP_DIR/host-b/facts.json" 'd["keystone_version"] = "30.0.0"'
  tool report --release 2026.1 "$TMP_DIR/host-a" "$TMP_DIR/host-b"
  assert_eq "majors that differ exit 1" "1" "$RC"
  assert_contains "the stop" "$OUT" "STOP hosts.release: the hosts run Keystone majors that differ (host-a: 29.1.1; host-b: 30.0.0)"

  edit_json "$TMP_DIR/host-b/facts.json" 'd["keystone_version"] = "29.1.1"; d["alembic_versions"] = ["742c857f1dfb"]'
  rm "$TMP_DIR/host-a/api.json"
  tool report --release 2026.1 "$TMP_DIR/host-a" "$TMP_DIR/host-b"
  assert_contains "alembic versions that differ stop" "$OUT" "STOP hosts.schema:"
  assert_contains "the API record comes from the second bundle" "$OUT" "user: from-b (domain Default)"
}

@test "bundles that differ in the policy file or a domain file are unmapped" {
  kolla_conf | bundle "$TMP_DIR/host-a"
  kolla_conf | bundle "$TMP_DIR/host-b"
  edit_json "$TMP_DIR/host-a/facts.json" 'd["policy_file"] = "policy.yaml"'
  printf '%s\n' '"identity:list_users": "role:admin"' >"$TMP_DIR/host-a/policy.yaml"
  mkdir -p "$TMP_DIR/host-a/domains" "$TMP_DIR/host-b/domains"
  printf '%s\n' "[identity]" "driver = ldap" "[ldap]" "url = ldap://a.example" >"$TMP_DIR/host-a/domains/keystone.corp.conf"
  printf '%s\n' "[identity]" "driver = ldap" "[ldap]" "url = ldap://b.example" >"$TMP_DIR/host-b/domains/keystone.corp.conf"
  tool report --release 2026.1 "$TMP_DIR/host-a" "$TMP_DIR/host-b"
  assert_eq "report exits 0" "0" "$RC"
  assert_contains "the policy file differs" "$OUT" \
    "UNMAPPED hosts.policy.yaml: host-a: policy.yaml of 1 lines; host-b: no policy file; the file of host-a is evaluated"
  assert_contains "a domain value differs" "$OUT" \
    "UNMAPPED hosts.keystone.corp.conf.ldap.url: host-a: ldap://a.example; host-b: ldap://b.example; the value of host-a is evaluated"

  rm "$TMP_DIR/host-b/domains/keystone.corp.conf"
  tool report --release 2026.1 "$TMP_DIR/host-a" "$TMP_DIR/host-b"
  assert_contains "one bundle lacks the domain file" "$OUT" \
    "UNMAPPED hosts.keystone.corp.conf: only host-a hold domains/keystone.corp.conf; the files of host-a are evaluated"

  kolla_conf | bundle "$TMP_DIR/one/ctl"
  kolla_conf | sed 's/^expiration = 86400/expiration = 43200/' | bundle "$TMP_DIR/two/ctl"
  tool report --release 2026.1 "$TMP_DIR/one/ctl" "$TMP_DIR/two/ctl"
  assert_contains "bundles with the same name are labeled by their paths" "$OUT" \
    "UNMAPPED hosts.keystone.conf.token.expiration: $TMP_DIR/one/ctl: 86400; $TMP_DIR/two/ctl: 43200; the value of $TMP_DIR/one/ctl is evaluated"
}

@test "the fragment is sorted block YAML of double-quoted strings" {
  kolla_conf | bundle "$TMP_DIR/b"
  crontab_lines "$TMP_DIR/b" "0 0 * * 0 /usr/bin/fernet-rotate.sh"
  report_bundle 2026.1 "$TMP_DIR/b"
  assert_eq "the fragment" 'spec:
  openStackRelease: "2026.1"
  services:
    keystone:
      extraConfig:
        token:
          allow_expired_window: "172800"
          expiration: "86400"
          revoke_by_id: "false"
      rotationInterval: "168h"' "$(cat "$TMP_DIR/out/controlplane-fragment.yaml")"
  assert_eq "report.json has every field" \
    '["admin", "catalog", "credential_keys", "fernet", "findings", "release", "result", "schema", "version"]' \
    "$(json_field "$TMP_DIR/out/report.json" 'sorted(d)')"
  assert_eq "a finding has every field" '["class", "id", "message", "source", "target", "value"]' \
    "$(json_field "$TMP_DIR/out/report.json" 'sorted(d["findings"][0])')"

  { kolla_conf; printf '%s\n' "[DEFAULT]" "max_param_size = 64"; } | bundle "$TMP_DIR/c"
  rm -r "$TMP_DIR/out"
  report_bundle 2026.1 "$TMP_DIR/c"
  assert_file_contains_fixed "DEFAULT sorts first" "$TMP_DIR/out/controlplane-fragment.yaml" '        DEFAULT:
          max_param_size: "64"
        token:'
}

@test "a finding or a note outside the sections of the text report is an error" {
  run python3 -I - "$TOOL" <<'PY'
import importlib.util
import sys

spec = importlib.util.spec_from_file_location("preflight", sys.argv[1])
preflight = importlib.util.module_from_spec(spec)
sys.modules["preflight"] = preflight
spec.loader.exec_module(preflight)
for make in (lambda: preflight.Finding("x", "unmapped", "keystone.conf", "m", "Configuratoin"),
             lambda: preflight.Report().note("Fernet key", "  line")):
    try:
        make()
        print("accepted")
    except ValueError as exc:
        print(exc)
PY
  assert_eq "both are rejected: $output" "finding x: unknown text section 'Configuratoin'
note 'line': unknown text section 'Fernet key'" "$output"
}

@test "report names each missing input and exits 2" {
  kolla_conf | bundle "$TMP_DIR/b"
  tool report --release 2026.1
  assert_eq "no bundle exits 2" "2" "$RC"
  assert_contains "the message names the bundle" "$OUT" "the following arguments are required: bundle"

  mkdir -p "$TMP_DIR/empty"
  tool report --release 2026.1 "$TMP_DIR/empty"
  assert_eq "no facts.json exits 2" "2" "$RC"
  assert_contains "the message names the directory" "$OUT" "ERROR: $TMP_DIR/empty holds no facts.json"

  tool report --release 2025.2 "$TMP_DIR/b"
  assert_eq "an unknown release exits 2" "2" "$RC"
  assert_contains "the message names the releases" "$OUT" "ERROR: unknown release 2025.2; known: 2026.1, 2026.2"

  rm "$TMP_DIR/b/api.json"
  tool report --release 2026.1 "$TMP_DIR/b"
  assert_eq "no api.json exits 2" "2" "$RC"
  assert_contains "the message names api.json" "$OUT" \
    "ERROR: no bundle holds api.json; run collect without --skip-api on one host"

  kolla_conf | bundle "$TMP_DIR/c"
  cp "$TOOL" "$TMP_DIR/keystone-preflight.py"
  RC=0
  OUT="$(python3 "$TMP_DIR/keystone-preflight.py" report --release 2026.1 "$TMP_DIR/c" 2>&1)" || RC=$?
  assert_eq "a copy outside a checkout exits 2" "2" "$RC"
  assert_contains "the message names the catalog" "$OUT" "/catalogs/2026.1.json; run report from a checkout"

  edit_json "$TMP_DIR/c/facts.json" 'd["version"] = 2'
  tool report --release 2026.1 "$TMP_DIR/c"
  assert_eq "another facts.json version exits 2" "2" "$RC"
  assert_contains "the message names the version" "$OUT" "is not a facts.json of version 1"

  kolla_conf | bundle "$TMP_DIR/d"
  mkdir -p "$TMP_DIR/out"
  printf 'x\n' >"$TMP_DIR/out/keep"
  report_bundle 2026.1 "$TMP_DIR/d"
  assert_eq "a used --out exits 2" "2" "$RC"
  assert_eq "the file stays" "x" "$(cat "$TMP_DIR/out/keep")"
}

# ---------------------------------------------------------------------------
# tables and the checks that keep them true
# ---------------------------------------------------------------------------

# check_owned <config_ownership.go> <reconcile_config.go> <keystone_types.go>
# <tables.json> — every OwnedConfigKeys entry is in compare, not_carried or
# special, and each owned compare value is the literal operatorDefaults
# renders, or the default of FernetSpec.MaxActiveKeys. Prints one line per
# discrepancy and exits 1 on any.
check_owned() {
  python3 -I - "$@" <<'PY'
import json
import re
import sys

ownership, render, types = (open(p).read() for p in sys.argv[1:4])
tables = json.load(open(sys.argv[4]))
bad = []
covered = {(r["section"], r["key"]) for r in tables["compare"] + tables["special"]}
covered |= {(k[0], k[1]) for g in tables["not_carried"] for k in g["keys"]}
for section, key in re.findall(r'\{Section: "([^"]+)", Key: "([^"]+)"', ownership):
    if (section, key) not in covered and (section, "*") not in covered:
        bad.append(f"[{section}] {key} of OwnedConfigKeys is in no table")
body = render[render.index("func operatorDefaults("):]
body = body[:body.index("\n}\n")]
literals, section = {}, None
for line in body.splitlines():
    opener = re.match(r'\s*"([^"]+)": \{$', line)
    literal = re.match(r'\s*"([^"]+)":\s*"([^"]*)",', line)
    assigned = re.match(r'\s*defaults\["([^"]+)"\]\["([^"]+)"\] = "([^"]*)"', line)
    if opener:
        section = opener.group(1)
    elif literal and section:
        literals[(section, literal.group(1))] = literal.group(2)
    elif assigned:
        literals[(assigned.group(1), assigned.group(2))] = assigned.group(3)
fernet = types[types.index("type FernetSpec struct"):]
literals[("fernet_tokens", "max_active_keys")] = re.search(
    r"\+kubebuilder:default=(\d+)\s*\n\s*MaxActiveKeys\s+int32", fernet).group(1)
for row in tables["compare"]:
    want = literals.get((row["section"], row["key"]))
    if row["owned"] and want != row["cobaltcore"]:
        bad.append(f"[{row['section']}] {row['key']}: compare holds {row['cobaltcore']}, the operator renders {want}")
print("\n".join(bad))
sys.exit(1 if bad else 0)
PY
}

# check_releases <releases dir> <tables.json> — one releases row per
# directory, with the major of its keystone: pin.
check_releases() {
  python3 -I - "$@" <<'PY'
import json
import os
import re
import sys

releases, tables = sys.argv[1], json.load(open(sys.argv[2]))
rows = {r["release"]: r for r in tables["releases"]}
bad = []
dirs = sorted(d for d in os.listdir(releases) if os.path.isfile(os.path.join(releases, d, "source-refs.yaml")))
for d in dirs:
    pin = re.search(r'^keystone:\s*"?(\d+)\.', open(os.path.join(releases, d, "source-refs.yaml")).read(), re.M)
    if d not in rows:
        bad.append(f"{d} has no releases row")
    elif pin is None or rows[d]["keystone_major"] != int(pin.group(1)):
        bad.append(f"{d}: the row has major {rows[d]['keystone_major']}, the keystone: pin {pin and pin.group(1)}")
bad += [f"the row {r} has no directory" for r in rows if r not in dirs]
print("\n".join(bad))
sys.exit(1 if bad else 0)
PY
}

# check_ldap_fields <reconcile_identitybackends.go> <tables.json> — one
# ldap_fields row per option renderDomainConf assigns from a typed field.
check_ldap_fields() {
  python3 -I - "$@" <<'PY'
import json
import re
import sys

src, tables = open(sys.argv[1]).read(), json.load(open(sys.argv[2]))
body = src[src.index("func (r *KeystoneReconciler) renderDomainConf("):]
body = body[:body.index("\n}\n")]
literal = re.search(r"ldap := map\[string\]string\{(.*?)\n\t\}", body, re.S).group(1)
options = set(re.findall(r'"([a-z_]+)":\s+[A-Za-z]', literal))
options |= set(re.findall(r'setIfNonEmpty\("([a-z_]+)"', body))
options |= set(re.findall(r'ldap\["([a-z_]+)"\] = [^"\s]', body))
rows = {r["option"] for r in tables["ldap_fields"]}
bad = [f"{o} of renderDomainConf has no ldap_fields row" for o in sorted(options - rows)]
bad += [f"the ldap_fields row {o} is no option of renderDomainConf" for o in sorted(rows - options)]
print("\n".join(bad))
sys.exit(1 if bad else 0)
PY
}

@test "tables prints the five tables" {
  tool tables
  assert_eq "tables exits 0" "0" "$RC"
  printf '%s\n' "$OUT" >"$TMP_DIR/tables.json"
  assert_eq "the keys" '["compare", "ldap_fields", "not_carried", "releases", "special"]' \
    "$(json_field "$TMP_DIR/tables.json" 'sorted(d)')"
  assert_eq "every LDAP option has one row" "19" "$(json_field "$TMP_DIR/tables.json" 'len({r["option"] for r in d["ldap_fields"]})')"
}

@test "every owned key is in a table, with the value the operator renders" {
  python3 "$TOOL" tables >"$TMP_DIR/tables.json"
  local api="$PROJECT_ROOT/operators/keystone/api/v1alpha1"
  local render="$PROJECT_ROOT/operators/keystone/internal/controller/reconcile_config.go"
  run check_owned "$api/config_ownership.go" "$render" "$api/keystone_types.go" "$TMP_DIR/tables.json"
  assert_eq "the check passes: $output" "0" "$status"

  sed 's#^\t// \[token\]$#&\n\t{Section: "token", Key: "cache_time", OwnedBy: "operator-computed"},#' \
    "$api/config_ownership.go" >"$TMP_DIR/config_ownership.go"
  run check_owned "$TMP_DIR/config_ownership.go" "$render" "$api/keystone_types.go" "$TMP_DIR/tables.json"
  assert_eq "an added owned key fails" "1" "$status"
  assert_eq "the line names it" "[token] cache_time of OwnedConfigKeys is in no table" "$output"

  sed 's|"provider": "fernet",|"provider": "jws",|' "$render" >"$TMP_DIR/reconcile_config.go"
  run check_owned "$api/config_ownership.go" "$TMP_DIR/reconcile_config.go" "$api/keystone_types.go" "$TMP_DIR/tables.json"
  assert_eq "a changed literal fails" "1" "$status"
  assert_eq "the line names it" "[token] provider: compare holds fernet, the operator renders jws" "$output"
}

@test "one releases row per release directory, with the major of its keystone pin" {
  python3 "$TOOL" tables >"$TMP_DIR/tables.json"
  run check_releases "$PROJECT_ROOT/releases" "$TMP_DIR/tables.json"
  assert_eq "the check passes: $output" "0" "$status"

  local release
  for release in "$PROJECT_ROOT"/releases/*/; do
    release="$(basename "$release")"
    mkdir -p "$TMP_DIR/releases/$release"
    cp "$PROJECT_ROOT/releases/$release/source-refs.yaml" "$TMP_DIR/releases/$release/"
  done
  sed -i 's/^keystone: "30\./keystone: "31./' "$TMP_DIR/releases/2026.2/source-refs.yaml"
  run check_releases "$TMP_DIR/releases" "$TMP_DIR/tables.json"
  assert_eq "a changed major fails" "1" "$status"
  assert_eq "the line names it" "2026.2: the row has major 30, the keystone: pin 31" "$output"
}

@test "one ldap_fields row per option renderDomainConf takes from a typed field" {
  python3 "$TOOL" tables >"$TMP_DIR/tables.json"
  local render="$PROJECT_ROOT/operators/keystone/internal/controller/reconcile_identitybackends.go"
  run check_ldap_fields "$render" "$TMP_DIR/tables.json"
  assert_eq "the check passes: $output" "0" "$status"

  edit_json "$TMP_DIR/tables.json" 'd["ldap_fields"] = [r for r in d["ldap_fields"] if r["option"] != "url"]'
  run check_ldap_fields "$render" "$TMP_DIR/tables.json"
  assert_eq "a removed row fails" "1" "$status"
  assert_eq "the line names it" "url of renderDomainConf has no ldap_fields row" "$output"
}

@test "the script parses as Python 3.9" {
  run python3 -I -c 'import ast, sys; ast.parse(open(sys.argv[1]).read(), feature_version=(3, 9))' "$TOOL"
  assert_eq "ast.parse with feature_version 3.9 passes: $output" "0" "$status"
}
