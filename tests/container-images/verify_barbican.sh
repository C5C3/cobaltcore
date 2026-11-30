#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify barbican container image meets requirements
# Usage: bash tests/container-images/verify_barbican.sh [image_name]
# Default image: c5c3/barbican:22.0.0
# Requires: Docker daemon running

set -euo pipefail

IMAGE="${1:-c5c3/barbican:22.0.0}"

PASS=0
FAIL=0

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=tests/lib/assertions.sh
source "$SCRIPT_DIR/../lib/assertions.sh"
# shellcheck source=tests/lib/build_tools.sh
source "$SCRIPT_DIR/../lib/build_tools.sh"
# shellcheck source=tests/lib/uwsgi.sh
source "$SCRIPT_DIR/../lib/uwsgi.sh"

# --- Test 1: barbican-manage --version outputs version and exits 0 ---
test_barbican_manage_version() {
  echo "Test: barbican-manage --version succeeds"
  local version exit_code=0
  version=$(docker run --rm "$IMAGE" barbican-manage --version 2>&1) || exit_code=$?

  assert_eq "barbican-manage --version exits 0" "0" "$exit_code"
  assert_not_empty "version output is non-empty" "$version"
}

# --- Test 2: barbican-status console script runs ---
test_barbican_status_help() {
  echo "Test: barbican-status --help succeeds"
  # Plain --help needs no config and no database, so it proves a second
  # console script uv generated is runnable.
  local help_output exit_code=0
  help_output=$(docker run --rm "$IMAGE" barbican-status --help 2>&1) || exit_code=$?

  assert_eq "barbican-status --help exits 0" "0" "$exit_code"
  assert_not_empty "help output is non-empty" "$help_output"
}

# --- Test 3: barbican is importable ---
test_barbican_importable() {
  echo "Test: barbican imports cleanly"
  local exit_code=0
  docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "import barbican" > /dev/null 2>&1 || exit_code=$?

  assert_eq "import barbican exits 0" "0" "$exit_code"
}

# --- Test 4: the OpenBao secret-store backend loads as a plugin ---
test_vault_backend_loadable() {
  echo "Test: vault secret store entry point and castellan vault driver load"
  # This is the OpenBao backend contract. Neither half is reached by module
  # path at runtime, so neither is asserted by one here: barbican resolves
  # [secretstore] enabled_secretstore_plugins = vault_plugin through the
  # stevedore entry point in the barbican.secretstore.plugin namespace, and
  # castellan_secret_store resolves [key_manager] backend = vault through
  # key_manager.API(), a DriverManager lookup in the castellan.drivers
  # namespace. Entry-point metadata is the packaging artefact this image is
  # known to lose pieces of (uv's --prefix mode already drops the PBR
  # wsgi_scripts entry barbican-wsgi-api), and importing either module by path
  # would go green off the .py file on disk while the runtime lookup raises
  # stevedore NoMatches on the first secret write against OpenBao.
  # Stderr is captured rather than discarded: a dropped entry point, a moved
  # plugin module and an unresolved castellan driver otherwise collapse into
  # the same bare exit code that has to be reproduced by hand to tell apart.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'from importlib.metadata import entry_points
eps = {e.name: e for e in entry_points(group="barbican.secretstore.plugin")}
eps["vault_plugin"].load()
drivers = {e.name: e for e in entry_points(group="castellan.drivers")}
drivers["vault"].load()' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "vault_plugin entry point and castellan vault driver load" "0" "$exit_code"
}

# --- Test 5: the uWSGI module path and its application symbol resolve ---
test_wsgi_module_resolvable() {
  echo "Test: barbican.wsgi.api resolves and binds application"
  # The barbican-operator launches uWSGI with the module:symbol pair
  # barbican.wsgi.api:application, so both halves have to exist in the image.
  # Resolve the module spec instead of importing it: importing
  # barbican.wsgi.api executes app.get_api_wsgi_script() at module level,
  # which loads the paste config from the hardcoded
  # /etc/barbican/barbican-api-paste.ini, and the bare image does not contain
  # that file. find_spec answers half the question this test asks — is the
  # module path the operator hands uWSGI resolvable — without running
  # module-level code, so do not simplify it into a plain import.
  # ast.parse over the module source answers the other half without executing
  # it either. Both pinned releases open with an `application = None` sentinel
  # and only rebind it inside `with threading.Lock():`, so the direct children
  # of the module node are not enough: the walk has to reach into nested
  # statement bodies (`with`, `if`, `try`), and a tree whose only binding is
  # that sentinel has to be rejected. It stops at every scope boundary though
  # (FunctionDef, AsyncFunctionDef, ClassDef, Lambda), because uWSGI looks
  # `application` up as a module global and a binding in a nested scope is a
  # different symbol. Were a partial upstream restructure to move the lock
  # block into a helper and leave the sentinel behind, counting that helper's
  # assignment would ship an image where uWSGI binds `application` to None and
  # every request to barbican-api fails.
  # Stderr is captured rather than discarded, so an unresolvable module and a
  # renamed symbol do not collapse into the same bare exit code.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import ast, importlib.util, sys
spec = importlib.util.find_spec("barbican.wsgi.api")
if spec is None or spec.origin is None:
    sys.exit("barbican.wsgi.api does not resolve to a module file")
tree = ast.parse(open(spec.origin).read())
nested = {id(c) for n in ast.walk(tree)
          if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef, ast.Lambda))
          for c in ast.walk(n) if c is not n}
bindings = [n for n in ast.walk(tree)
            if isinstance(n, ast.Assign) and id(n) not in nested
            for t in n.targets if isinstance(t, ast.Name) and t.id == "application"]
if not bindings:
    sys.exit("barbican.wsgi.api binds no module-level application")
if all(isinstance(b.value, ast.Constant) and b.value.value is None for b in bindings):
    sys.exit("barbican.wsgi.api only binds application = None at module level")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "barbican.wsgi.api resolves and binds application" "0" "$exit_code"
}

# --- Test 6: runs as openstack user ---
test_runs_as_openstack_user() {
  echo "Test: container runs as openstack user"
  local whoami_output exit_code=0
  whoami_output=$(docker run --rm "$IMAGE" whoami 2>&1) || exit_code=$?

  assert_eq "whoami exits 0" "0" "$exit_code"
  assert_eq "whoami outputs openstack" "openstack" "$whoami_output"
}

# --- Test 7: no build tools in final image ---
test_no_build_tools_in_final_image() {
  echo "Test: no build tools in final image"
  assert_no_build_tools
}

# --- Test 8: uwsgi is runnable (serves barbican-api at runtime) ---
test_uwsgi_runnable() {
  echo "Test: uwsgi --version succeeds"
  # Proves the venv's uwsgi, which links libpython3.12.so.1.0, starts.
  local version exit_code=0
  version=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/uwsgi --version 2>&1) || exit_code=$?

  assert_eq "uwsgi --version exits 0" "0" "$exit_code"
  assert_not_empty "uwsgi version output is non-empty" "$version"
  assert_uwsgi_imports barbican
  assert_uwsgi_graceful_shutdown
  assert_uwsgi_max_fd
}

# --- Test 9: a clean-up batch that lost to a concurrent write is retried ---
test_db_clean_retry_patch_applied() {
  echo "Test: a deadlocked db clean-up batch is retried and committed"
  # Proves both build paths applied
  # patches/barbican/2026.1/0001-add-batched-db-cleanup-to-prevent-innodb-buffer-pool-exhaustion.patch
  # and patches/barbican/<release>/000N-retry-a-clean-up-batch-that-conflicts-with-a-concurrent-write.patch.
  # One soft-deleted transport key is committed to an in-memory database,
  # and the first commit of the clean-up raises DBDeadlock, which oslo.db
  # raises for 1213 and 1205 and subclasses for MariaDB's 1020
  # (DBConsistencyError). The patched image rolls the batch back,
  # runs it again and commits it: one row in two commits. An unpatched 2026.2
  # image lets the DBDeadlock escape, and an unpatched 2026.1 image deletes
  # the row without any commit, because 22.0.0 commits once at the end of
  # barbican-manage db clean. The second commit calls the real one, the
  # retry's wait is mocked, and stderr is echoed on failure so the reason is
  # named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc
from oslo_utils import timeutils

from barbican.common import config
from barbican.model import clean
from barbican.model import models
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

key = models.TransportKey("plugin", "key")
key.deleted = True
key.deleted_at = timeutils.utcnow()
repo.get_session().add(key)
repo.commit()

real_commit = repo.commit
calls = []


def commit():
    calls.append(None)
    if len(calls) == 1:
        raise db_exc.DBDeadlock()
    real_commit()


with mock.patch.object(clean.repo, "commit", side_effect=commit) as commits, \
        mock.patch("time.sleep"):
    removed = clean.cleanup_softdeletes(models.TransportKey)
left = repo.get_session().query(models.TransportKey).count()
if removed != 1 or commits.call_count != 2 or left != 0:
    sys.exit("removed %d rows in %d commits with %d left, want 1 row in "
             "2 commits with 0 left" % (removed, commits.call_count, left))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a deadlocked clean-up batch is retried and committed" "0" "$exit_code"
}

# --- Test 10: the OpenBao storage index of a write is sent with the read ---
test_vault_index_patch_applied() {
  echo "Test: the storage index of a Vault write is sent with the next read"
  # Proves both build paths applied
  # patches/barbican/<release>/000N-carry-the-openbao-storage-index-from-a-write-to-its-reads.patch.
  # The adapter the patch mounts on castellan's requests session sends a
  # POST whose response carries X-Vault-Index, records that index, and
  # sends the GET that requires it with X-Vault-Index and
  # X-Vault-Inconsistent: forward-active-node. The transport below the
  # adapter is mocked, so no server is needed. An unpatched image fails on
  # the import of _StorageIndexAdapter, and stderr is echoed on failure so
  # the reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

import requests

from barbican.plugin.vault_secret_store import _StorageIndexAdapter
from barbican.plugin.vault_secret_store import _StorageIndexState

sent = []


def send(adapter, request, **kwargs):
    sent.append(request)
    response = requests.Response()
    response.status_code = 200
    response.request = request
    if request.method == "POST":
        response.headers["X-Vault-Index"] = "idx-1"
    return response


state = _StorageIndexState()
adapter = _StorageIndexAdapter(state)
url = "https://bao.example:8200/v1/barbican/data/key"
with mock.patch.object(requests.adapters.HTTPAdapter, "send",
                       autospec=True, side_effect=send):
    adapter.send(requests.Request("POST", url, json={}).prepare())
    state.required = state.written
    adapter.send(requests.Request("GET", url).prepare())
read = sent[-1].headers
got = (state.written, read.get("X-Vault-Index"),
       read.get("X-Vault-Inconsistent"))
want = ("idx-1", "idx-1", "forward-active-node")
if got != want:
    sys.exit("recorded index, sent index and consistency header are %r, "
             "want %r" % (got, want))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "the storage index of a write is sent with the read" "0" "$exit_code"
}

# --- Test 11: a secret metadata write that lost to a concurrent write is retried ---
test_secret_metadata_retry_patch_applied() {
  echo "Test: a secret metadata write that lost to a concurrent write is retried"
  # Proves the image build applied
  # patches/barbican/<release>/000N-retry-secret-metadata-writes-that-conflict-with-a-concurrent-write.patch
  # (#1752). create_replace_user_metadata, create_replace_user_metadatum and
  # delete_metadatum of SecretUserMetadatumRepo delete and insert rows of
  # secret_user_metadata in the request's transaction. Under concurrent
  # writes MariaDB fails them with error 1213 (a deadlock on a gap of the
  # unique index) or 1020, which oslo.db raises as DBDeadlock and its
  # subclass DBConsistencyError. Each method is called once on a secret
  # committed to an in-memory database, and its first INSERT or DELETE raises
  # DBDeadlock after the statement ran: the patched image rolls the session
  # back, runs the method again and stores the metadata, an unpatched image
  # lets the error escape. The retry's wait is mocked, and stderr is echoed
  # on failure so the reason is named.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc
from sqlalchemy import orm as sa_orm

from barbican.common import config
from barbican.model import models
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

session = repo.get_session()
project = models.Project()
project.external_id = "verify"
project.save(session=session)
secret = models.Secret()
secret.project_id = project.id
secret.save(session=session)
secret_id = secret.id
repo.commit()

metadata = repo.get_secret_user_meta_repository()
real_save = models.SecretUserMetadatum.save
real_delete = sa_orm.Query.delete
state = {}


def lose_once():
    if state["lost"] is None:
        state["lost"] = True
        raise db_exc.DBDeadlock()


def save(model, session=None):
    real_save(model, session=session)
    if state["statement"] == "insert":
        lose_once()


def delete(query, *args, **kwargs):
    count = real_delete(query, *args, **kwargs)
    if state["statement"] == "delete":
        lose_once()
    return count


def check(name, statement, want, call):
    state.update(statement=statement, lost=None)
    try:
        with mock.patch.object(models.SecretUserMetadatum, "save",
                               autospec=True, side_effect=save), \
                mock.patch.object(sa_orm.Query, "delete", autospec=True,
                                  side_effect=delete), \
                mock.patch("time.sleep"):
            call()
    except db_exc.DBDeadlock:
        sys.exit("%s lets a DBDeadlock escape: the write is not retried"
                 % name)
    repo.commit()
    got = metadata.get_metadata_for_secret(secret_id)
    if not state["lost"] or got != want:
        sys.exit("%s: conflict raised: %s, metadata %r, want %r"
                 % (name, bool(state["lost"]), got, want))


check("create_replace_user_metadata", "insert", {"a": "1", "b": "2"},
      lambda: metadata.create_replace_user_metadata(
          secret_id, {"a": "1", "b": "2"}))
check("create_replace_user_metadatum", "insert", {"a": "3", "b": "2"},
      lambda: metadata.create_replace_user_metadatum(secret_id, "a", "3"))
check("delete_metadatum", "delete", {"b": "2"},
      lambda: metadata.delete_metadatum(secret_id, "a"))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "secret metadata writes are retried after a conflict" "0" "$exit_code"
}

# --- Test 12: the five 204 answers carry no body ---
test_no_body_on_204_patch_applied() {
  echo "Test: the five 204 handlers answer without a body"
  # Proves the image build applied
  # patches/barbican/<release>/000N-do-not-send-a-json-body-with-204-responses.patch
  # (#1811). Upstream exposes the handlers of DELETE
  # /secrets/{id}/metadata/{key}, PUT and DELETE /project-quotas/{project},
  # and POST and DELETE /secret-stores/{id}/preferred with template='json',
  # so pecan sends the body null with their 204, and Envoy answers the client
  # 502. Each request is sent with Accept: application/json to the WSGI
  # application over an in-memory database, as in Test 11. policy_enforcer =
  # None skips RBAC the way upstream's BarbicanAPIBaseTestCase._build_context
  # does, and is_multiple_backends_enabled is mocked, because the bare image
  # has no secret-store configuration. Three error answers follow: the quota
  # PUT without a body expects 400, the quota and preferred-store DELETEs with
  # nothing left to delete expect 404, and each must carry a JSON object,
  # which python-barbicanclient and Tempest read the error from. An unpatched
  # image exits 1 with one line per 204 request, and stderr is echoed on
  # failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import json
import sys
from unittest import mock

import webob

from barbican.api import app
from barbican.common import config
from barbican import context
from barbican.model import models
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

session = repo.get_session()
project = models.Project()
project.external_id = "verify"
project.save(session=session)
secret = models.Secret()
secret.project_id = project.id
secret.save(session=session)
store = models.SecretStores(name="verify", store_plugin="store_crypto")
store.save(session=session)
secret_id, store_id = secret.id, store.id
repo.get_secret_user_meta_repository().create_replace_user_metadatum(
    secret_id, "extra", "1")
repo.commit()
repo.clear()

wsgi_app = app.build_wsgi_app(transactional=True)
bad = []


def call(method, path, body=None, want_status=204):
    request = webob.Request.blank(path, method=method)
    request.accept = "application/json"
    if body is not None:
        request.content_type = "application/json"
        request.body = body
    ctx = context.RequestContext(project_id="verify", is_admin=True)
    ctx.policy_enforcer = None
    request.environ["barbican.context"] = ctx
    response = request.get_response(wsgi_app)
    if want_status == 204:
        got = (response.status_int, response.body)
        want = (204, b"")
        ok = got == want
    else:
        got = (response.status_int, response.content_type, response.body)
        want = (want_status, "application/json", "a JSON object")
        ok = (got[:2] == want[:2]
              and isinstance(json.loads(response.body), dict))
    if not ok:
        bad.append("%s %s answers %r, want %r" % (method, path, got, want))


with mock.patch("barbican.common.utils.is_multiple_backends_enabled",
                return_value=True):
    call("DELETE", "/secrets/%s/metadata/extra" % secret_id)
    call("PUT", "/project-quotas/verify",
         json.dumps({"project_quotas": {}}).encode())
    call("DELETE", "/project-quotas/verify")
    call("POST", "/secret-stores/%s/preferred" % store_id)
    call("DELETE", "/secret-stores/%s/preferred" % store_id)
    call("PUT", "/project-quotas/verify", b"", want_status=400)
    call("DELETE", "/project-quotas/verify", want_status=404)
    call("DELETE", "/secret-stores/%s/preferred" % store_id, want_status=404)

if bad:
    sys.exit("\n".join(bad))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "the five 204 handlers send no body and JSON errors" "0" "$exit_code"
}

# --- Test 13: the clean-up commits 500 rows per batch and can pause ---
test_db_clean_batch_options_patch_applied() {
  echo "Test: db clean commits small batches and pauses after each commit"
  # Proves both build paths applied
  # patches/barbican/2026.1/0006-commit-the-clean-up-in-small-batches-with-an-optional-pause.patch
  # and patches/barbican/2026.2/0005-commit-the-clean-up-in-small-batches-with-an-optional-pause.patch.
  # Five soft-deleted transport keys are committed to an in-memory database
  # and cleaned with batch_size=2 and batch_pause_ms=7: three committed
  # batches, each followed by a 7 ms pause. oslo.db calls time.sleep(0) on
  # each sqlite connection checkout, so only non-zero waits count. An
  # unpatched image has neither default nor the keyword and fails with an
  # AttributeError. The help text is squeezed to single spaces, because
  # argparse wraps it, and stderr is echoed on failure so the reason is named.
  local exit_code=0 err="" help="" out=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_utils import timeutils

from barbican.common import config
from barbican.model import clean
from barbican.model import models
from barbican.model import repositories as repo

if (clean.DEFAULT_CLEANUP_BATCH_SIZE, clean.DEFAULT_CLEANUP_BATCH_PAUSE_MS) \
        != (500, 0):
    sys.exit("defaults %r, want (500, 0)" % (
        (clean.DEFAULT_CLEANUP_BATCH_SIZE,
         clean.DEFAULT_CLEANUP_BATCH_PAUSE_MS),))

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

for _ in range(5):
    key = models.TransportKey("plugin", "key")
    key.deleted = True
    key.deleted_at = timeutils.utcnow()
    repo.get_session().add(key)
repo.commit()

with mock.patch.object(clean.time, "sleep") as sleep, \
        mock.patch.object(clean.repo, "clear"):
    clean.clean_command(None, -1, False, False, False, None,
                        batch_size=2, batch_pause_ms=7)
waits = [c.args[0] for c in sleep.call_args_list if c.args[0]]
left = repo.get_session().query(models.TransportKey).count()
if waits != [0.007] * 3 or left != 0:
    sys.exit("waited %r with %d rows left, want [0.007] * 3 with 0 left"
             % (waits, left))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"
  assert_eq "five rows in batches of 2 pause three times for 7 ms" "0" "$exit_code"

  exit_code=0
  help=$(docker run --rm "$IMAGE" barbican-manage db clean --help 2>/dev/null) || exit_code=$?
  help=$(printf '%s' "$help" | tr -s '[:space:]' ' ')
  assert_eq "barbican-manage db clean --help exits 0" "0" "$exit_code"
  assert_contains "--help lists --batch-size with its default" "$help" \
    "--batch-size <rows>, -b <rows> Number of rows to change per committed batch. Default is 500."
  assert_contains "--help lists --batch-pause-ms with its default" "$help" \
    "--batch-pause-ms <milliseconds> Milliseconds to wait after each committed batch; 0 disables the pause. Default is 0."

  exit_code=0
  out=$(docker run --rm "$IMAGE" barbican-manage db clean --batch-size 0 --db-url sqlite:// 2>&1) || exit_code=$?
  assert_eq "db clean --batch-size 0 exits 1" "1" "$exit_code"
  assert_contains "db clean --batch-size 0 names the bound" "$out" \
    "ERROR: batch_size must be at least 1, got 0"
}

# --- Test 14: a commit that raises leaves no prepared session behind ---
test_request_session_cleared_patch_applied() {
  echo "Test: the request session is cleared after a failed commit"
  # Proves both build paths applied
  # patches/barbican/2026.1/0007-clear-the-request-session-when-its-commit-fails.patch
  # and patches/barbican/2026.2/0006-clear-the-request-session-when-its-commit-fails.patch.
  # The transaction hook is built with a commit that raises
  # DBConnectionError, as a commit does on a socket read timeout, and runs
  # after a transactional request on an in-memory database. The patched hook
  # re-raises and clears the thread's session, so the next get_session()
  # returns a new session that runs SELECT 1. An unpatched hook skips the
  # clear and returns the old session, which SQLAlchemy leaves in prepared
  # state after a real failed commit. stderr is echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import sys
from unittest import mock

from oslo_db import exception as db_exc
import sqlalchemy

from barbican.api import hooks
from barbican.common import config
from barbican.model import repositories as repo

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

with mock.patch.object(repo, "commit",
                       side_effect=db_exc.DBConnectionError()):
    hook = hooks.BarbicanTransactionHook()
state = mock.Mock(spec=["request", "controller"])
state.controller = None
state.request = mock.Mock(spec=["transactional", "error"])
state.request.transactional = True
state.request.error = False

old = repo.get_session()
try:
    hook.after(state)
    sys.exit("after() did not re-raise the failed commit")
except db_exc.DBConnectionError:
    pass
new = repo.get_session()
if new is old:
    sys.exit("after() kept the session of the failed commit")
if new.execute(sqlalchemy.text("SELECT 1")).scalar() != 1:
    sys.exit("the new session does not run SELECT 1")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "a failed commit leaves a new, usable session" "0" "$exit_code"
}

# --- Test 15: soft-deleted dependents go with their parent ---
test_db_clean_dependents_patch_applied() {
  echo "Test: db clean deletes soft-deleted metadata set after their secret with it"
  # Proves both build paths applied
  # patches/barbican/2026.1/0008-delete-soft-deleted-dependents-with-their-parent-in-the-clean-up.patch
  # and patches/barbican/2026.2/0007-delete-soft-deleted-dependents-with-their-parent-in-the-clean-up.patch.
  # Foreign keys are enforced on the in-memory database through
  # PRAGMA foreign_keys=ON on connect, as barbican/tests/database_utils.py
  # does. First check: a secret soft-deleted at S whose store and user
  # metadata carry S+1 s is cleaned with the cutoff at S+0.5 s, and all three
  # rows go. An unpatched image keeps the metadata and fails the DELETE of
  # the secret with "FOREIGN KEY constraint failed". Second check: three
  # soft-deleted transport keys and a secret that a SecretACL row blocks,
  # with a live store metadatum; clean_command raises DBReferenceError and
  # hands LOG.exception the 4 rows its batches committed (the keys and the
  # soft-deleted user metadatum). The failed batch rolls back, so the secret
  # and its live metadatum stay. The project id is read before the first
  # commit, because each batch detaches the loaded objects. stderr is echoed
  # on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import datetime
import sys
from unittest import mock

from sqlalchemy import event
from sqlalchemy.engine import Engine

from barbican.common import config
from barbican.model import clean
from barbican.model import models
from barbican.model import repositories as repo


@event.listens_for(Engine, "connect")
def _enforce_foreign_keys(dbapi_connection, connection_record):
    dbapi_connection.execute("PRAGMA foreign_keys=ON")


CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()
session = repo.get_session()

parent_at = datetime.datetime(2026, 11, 22, 10, 11, 43)
later = parent_at + datetime.timedelta(seconds=1)
between = parent_at + datetime.timedelta(microseconds=500000)

project = models.Project()
project.external_id = "p"
project.save(session)
project_id = project.id


def secret_with_metadata(store_deleted):
    secret = models.Secret()
    secret.project_id = project_id
    secret.deleted = True
    secret.deleted_at = parent_at
    secret.save(session)
    store = models.SecretStoreMetadatum("k", "v")
    user = models.SecretUserMetadatum("k", "v")
    for row, deleted in ((store, store_deleted), (user, True)):
        row.secret_id = secret.id
        row.deleted = deleted
        row.deleted_at = later if deleted else None
        row.save(session)
    if not store_deleted:
        models.SecretACL(secret.id, "read").save(session)


def rows():
    s = repo.get_session()
    return tuple(s.query(m).count() for m in (
        models.Secret, models.SecretStoreMetadatum,
        models.SecretUserMetadatum))


secret_with_metadata(True)
repo.commit()
total = clean.cleanup_all(threshold_date=between)
if total != 3 or rows() != (0, 0, 0):
    sys.exit("cleaned %r with %r rows left, want 3 with (0, 0, 0)"
             % (total, rows()))

for _ in range(3):
    key = models.TransportKey("plugin", "key")
    key.deleted = True
    key.deleted_at = parent_at
    repo.get_session().add(key)
secret_with_metadata(False)
repo.commit()
with mock.patch.object(clean.LOG, "exception") as log_exception, \
        mock.patch.object(clean.repo, "clear"):
    try:
        clean.clean_command(None, -1, False, False, False, None)
    except Exception as exc:
        failure = type(exc).__name__
    else:
        sys.exit("a secret with an ACL row was cleaned")
if failure != "DBReferenceError" or log_exception.call_args.args[1] != 4 \
        or rows() != (1, 1, 0):
    sys.exit("%s, %r entries counted, %r rows left, want DBReferenceError, "
             "4 and (1, 1, 0)" % (failure, log_exception.call_args.args[1],
                                  rows()))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "soft-deleted metadata stamped after their secret go with it, and a failed run counts its batches" "0" "$exit_code"
}

# --- Test 16: a request that writes below a secret locks it first ---
test_secret_lock_patch_applied() {
  echo "Test: a request that writes below a secret locks the secret first"
  # Proves both build paths applied
  # patches/barbican/2026.1/0009-lock-the-secret-before-a-request-writes-below-it.patch
  # and patches/barbican/2026.2/0008-lock-the-secret-before-a-request-writes-below-it.patch.
  # The requests go to the WSGI application over an in-memory database, as in
  # Test 12. SQLite renders no FOR UPDATE, so a wrapper around
  # Query.with_for_update records how many statements were sent before each
  # locking read, and a listener records the statements, BEGIN left out.
  # Three GET requests must not lock, and seven writing requests must lock
  # first. A consumer that is registered again after its delete must lock a
  # second time, right after its failed INSERT. A DELETE must have read its
  # whole JSON body when it locks, from a stream that WebOb takes for one that
  # cannot seek, as under uWSGI. A metadata PUT whose first lock fails must
  # answer 500 with a JSON body and store nothing. Both create_replace_*
  # methods must raise NotFound for a soft-deleted secret. Four more requests
  # must answer 404 with a JSON body and leave no live row: a metadata PUT
  # whose second lock finds no secret, and three requests whose secret is
  # deleted right after their rollback (the consumer that is registered again,
  # and a POST /consumers and a payload PUT that lose the insert of their
  # project).
  # deleted_after_rollback and lost_project_insert force these cases, as the
  # helpers in barbican/tests/database_utils.py do. An unpatched image exits 1
  # with one line per failed check, and stderr is echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import contextlib
import io
import json
import sys
from unittest import mock

from oslo_db import exception as db_exc
from oslo_utils import timeutils
from sqlalchemy import event
from sqlalchemy import orm as sa_orm
from sqlalchemy.engine import Engine
import webob

from barbican.api import app
from barbican.common import config
from barbican.common import exception
from barbican import context
from barbican.model import models
from barbican.model import repositories as repo

LOCK = "SELECT secrets.id AS secrets_id FROM secrets WHERE"

CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()

session = repo.get_session()
project = models.Project()
project.external_id = "verify"
project.save(session=session)
project_id = project.id
repo.commit()
repo.clear()

wsgi_app = app.build_wsgi_app(transactional=True)
real_with_for_update = sa_orm.Query.with_for_update
real_rollback = sa_orm.Session.rollback
real_find = repo.ProjectRepo.find_by_external_project_id
statements = []
locks = []
unread = []
stream = io.BytesIO(b"{}")
bad = []


@event.listens_for(Engine, "before_cursor_execute")
def _record(conn, cursor, statement, parameters, context_, executemany):
    if statement != "BEGIN":
        statements.append(" ".join(statement.split()))


def with_for_update(query, *args, **kwargs):
    locks.append(len(statements))
    unread.append(len(stream.getvalue()) - stream.tell())
    return real_with_for_update(query, *args, **kwargs)


@contextlib.contextmanager
def deleted_after_rollback(secret_id):
    rollbacks = []

    def rollback(session):
        real_rollback(session)
        rollbacks.append(session)
        if len(rollbacks) == 1:
            session.query(models.Secret).filter_by(id=secret_id).update(
                {"deleted": True, "deleted_at": timeutils.utcnow()},
                synchronize_session=False)
            session.commit()

    with mock.patch.object(sa_orm.Session, "rollback", rollback):
        yield


@contextlib.contextmanager
def lost_project_insert():
    lookups = []

    def find(*args, **kwargs):
        lookups.append(args)
        return real_find(*args, **kwargs) if len(lookups) > 1 else None

    with mock.patch.object(repo.ProjectRepo, "find_by_external_project_id",
                           find):
        yield


def new_secret(deleted=False):
    secret = models.Secret()
    secret.project_id = project_id
    secret.deleted = deleted
    secret.save(session=repo.get_session())
    secret_id = secret.id
    repo.commit()
    repo.clear()
    return secret_id


def call(method, path, body=None):
    del statements[:], locks[:]
    request = webob.Request.blank(path, method=method)
    request.accept = "application/json"
    if isinstance(body, dict):
        request.content_type = "application/json"
        request.body = json.dumps(body).encode()
    elif body is stream:
        request.content_type = "application/json"
        request.body_file_raw = stream
        request.content_length = len(stream.getvalue())
    elif body is not None:
        request.content_type = "text/plain"
        request.body = body.encode()
    ctx = context.RequestContext(project_id="verify", is_admin=True)
    ctx.policy_enforcer = None
    request.environ["barbican.context"] = ctx
    return request.get_response(wsgi_app)


def live_rows(model, secret_id):
    return repo.get_session().query(model).filter_by(
        secret_id=secret_id, deleted=False).count()


def expect(what, got, want):
    if got != want:
        bad.append("%s: %r, want %r" % (what, got, want))


def expect_not_found(what, response, secret_id):
    got = (response.status_int, response.content_type) + tuple(
        live_rows(model, secret_id) for model in (
            models.SecretUserMetadatum, models.SecretConsumerMetadatum,
            models.SecretStoreMetadatum, models.EncryptedDatum))
    repo.clear()
    expect(what, got, (404, "application/json", 0, 0, 0, 0))


def deleted_consumer():
    secret_id = new_secret()
    path = "/secrets/%s/consumers" % secret_id
    for method in ("POST", "DELETE"):
        response = call(method, path, consumer)
        expect("%s of a consumer" % method, response.status_int, 200)
    return secret_id, path


consumer = {"service": "s", "resource_type": "t", "resource_id": "r"}

with mock.patch.object(sa_orm.Query, "with_for_update", with_for_update):
    live = new_secret()
    for path in ("", "/metadata", "/acl"):
        response = call("GET", "/secrets/%s%s" % (live, path))
        expect("GET {id}%s, its status and locks" % path,
               (response.status_int, locks), (200, []))
    for method, path, body in (
            ("PUT", "/metadata", {"metadata": {"k": "v"}}),
            ("POST", "/metadata", {"key": "k2", "value": "v"}),
            ("PUT", "/metadata/k", {"key": "k", "value": "w"}),
            ("DELETE", "/metadata/k", None),
            ("POST", "/consumers", consumer),
            ("PUT", "/acl", {"read": {"users": ["u"]}}),
            ("DELETE", "", None)):
        response = call(method, "/secrets/%s%s" % (live, path), body)
        expect("%s {id}%s, its status class, the statements ahead of its "
               "first lock and its first statement" % (method, path),
               (response.status_int // 100, locks[:1],
                statements[0][:len(LOCK)]), (2, [0], LOCK))

    secret_id, path = deleted_consumer()
    response = call("POST", path, consumer)
    lock = 1 + next(i for i, statement in enumerate(statements)
                    if statement.startswith(
                        "INSERT INTO secret_consumer_metadata"))
    expect("a consumer registered again, its status, locks, the statement "
           "after its failed INSERT and its live rows",
           (response.status_int, locks, statements[lock][:len(LOCK)],
            live_rows(models.SecretConsumerMetadatum, secret_id)),
           (200, [0, lock], LOCK, 1))
    repo.clear()

    del unread[:]
    response = call("DELETE", "/secrets/%s" % new_secret(), stream)
    expect("DELETE with a JSON body, its status and the bytes left to read "
           "at its lock", (response.status_int, unread), (204, [0]))

gone = new_secret(deleted=True)
for name, args in (("create_replace_user_metadata", ({"k": "v"},)),
                   ("create_replace_user_metadatum", ("k", "v"))):
    raised = False
    try:
        getattr(repo.get_secret_user_meta_repository(), name)(gone, *args)
    except exception.NotFound:
        raised = True
    expect("%s of a deleted secret, NotFound and its live rows" % name,
           (raised, live_rows(models.SecretUserMetadatum, gone)), (True, 0))
    repo.rollback()
    repo.clear()

if hasattr(repo.SecretRepo, "lock_secret_by_id"):
    secret_id = new_secret()
    with mock.patch.object(repo.SecretRepo, "lock_secret_by_id",
                           side_effect=[True, False]):
        response = call("PUT", "/secrets/%s/metadata" % secret_id,
                        {"metadata": {"k": "v"}})
    expect_not_found("PUT metadata of a secret deleted after its lookup",
                     response, secret_id)
    with mock.patch.object(repo.SecretRepo, "lock_secret_by_id",
                           side_effect=db_exc.DBDeadlock()):
        try:
            response = call("PUT", "/secrets/%s/metadata" % secret_id,
                            {"metadata": {"k": "v"}})
            got = (response.status_int, response.content_type)
        except db_exc.DBDeadlock:
            got = "DBDeadlock left the application"
    expect("PUT metadata whose first lock fails, and its live rows",
           (got, live_rows(models.SecretUserMetadatum, secret_id)),
           ((500, "application/json"), 0))
    repo.clear()
else:
    bad.append("SecretRepo has no lock_secret_by_id")

secret_id, path = deleted_consumer()
with deleted_after_rollback(secret_id):
    response = call("POST", path, consumer)
expect_not_found("a consumer registered again below a secret deleted "
                 "after the rollback", response, secret_id)

for method, path, body in (("POST", "/consumers", consumer),
                           ("PUT", "", "payload")):
    secret_id = new_secret()
    with lost_project_insert(), deleted_after_rollback(secret_id):
        response = call(method, "/secrets/%s%s" % (secret_id, path), body)
    expect_not_found("%s {id}%s of a secret deleted after a lost project "
                     "insert" % (method, path), response, secret_id)

if bad:
    sys.exit("\n".join(bad))' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "writes below a secret lock it first, after their body, and answer 404 once it is deleted" "0" "$exit_code"
}

# --- Test 17: live dependents go with their soft-deleted parent ---
test_db_clean_live_dependents_patch_applied() {
  echo "Test: db clean deletes live rows with their soft-deleted secret"
  # Proves both build paths applied
  # patches/barbican/2026.1/0010-delete-live-dependents-with-their-soft-deleted-parent-in-the-clean-up.patch
  # and patches/barbican/2026.2/0009-delete-live-dependents-with-their-soft-deleted-parent-in-the-clean-up.patch.
  # Foreign keys are enforced as in Test 15. A soft-deleted and a live secret
  # each have a user metadatum, a key_id store metadatum and a consumer that
  # were never soft-deleted. With the cutoff 1 s after the delete and a batch
  # size of 1, cleanup_all must delete 4 rows in 3 commits (the store
  # metadatum goes with its secret), keep those of the live secret, log one
  # WARNING per model that names the deleted secret, and one that names its
  # key_id. An unpatched image fails this run on the foreign key. Then a
  # SecretACL row blocks a soft-deleted secret with a live user metadatum and
  # a live key_id, and a soft-deleted secret with a lower id has a live
  # key_id. With both secrets in one batch, cleanup_all must raise
  # DBReferenceError, send no DELETE but the one of the blocked secret, log
  # no WARNING, and log one ERROR that names the column and the secret. With
  # a batch for each it must raise the error again. The three rows must stay
  # both times. The ids are read before the first commit, because each batch
  # detaches the loaded objects. stderr is echoed on failure.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import datetime
import sys
from unittest import mock

from oslo_db import exception as db_exc
from sqlalchemy import event
from sqlalchemy.engine import Engine

from barbican.common import config
from barbican.model import clean
from barbican.model import models
from barbican.model import repositories as repo


@event.listens_for(Engine, "connect")
def _enforce_foreign_keys(dbapi_connection, connection_record):
    dbapi_connection.execute("PRAGMA foreign_keys=ON")


CONF = config.CONF
CONF.set_override("connection", "sqlite://", "database")
CONF.set_override("db_auto_create", True)
repo.setup_database_engine_and_factory()
session = repo.get_session()

deleted_at = datetime.datetime(2026, 11, 28, 13, 41, 2)
cutoff = deleted_at + datetime.timedelta(seconds=1)

project = models.Project()
project.external_id = "p"
project.save(session)
project_id = project.id


def new_secret(deleted):
    secret = models.Secret()
    secret.project_id = project_id
    secret.deleted = deleted
    secret.deleted_at = deleted_at if deleted else None
    secret.save(repo.get_session())
    return secret.id


def lines(log):
    return sorted(c.args[0] % c.args[1] for c in log.call_args_list)


gone, kept = new_secret(True), new_secret(False)
for secret_id in (gone, kept):
    for row in (models.SecretUserMetadatum("k", "v"),
                models.SecretStoreMetadatum("key_id", "stored"),
                models.SecretConsumerMetadatum(secret_id, project_id, "s",
                                               "t", "r")):
        row.secret_id = secret_id
        row.save(session)
repo.commit()
with mock.patch.object(clean.LOG, "warning") as log_warning, \
        mock.patch.object(clean.repo, "commit",
                          side_effect=repo.commit) as commit:
    try:
        total = clean.cleanup_all(threshold_date=cutoff, batch_size=1)
    except db_exc.DBReferenceError:
        sys.exit("the live rows below a soft-deleted secret fail the run")
rows = [repo.get_session().query(model).count() for model in (
    models.Secret, models.SecretUserMetadatum, models.SecretStoreMetadatum,
    models.SecretConsumerMetadatum)]
want = ["Clean-up batch for Secret/no-Order deletes 1 %s entries that were "
        "never soft-deleted, with the soft-deleted parents they reference: "
        "%s" % (name, gone) for name in (
            "SecretConsumerMetadatum", "SecretStoreMetadatum",
            "SecretUserMetadatum")]
want.append("Clean-up batch for Secret/no-Order deletes the live key_id "
            "stored of secret %s; its payload may still be in the secret "
            "store" % gone)
if (total, commit.call_count, rows, lines(log_warning)) != (
        4, 3, [1, 1, 1, 1], want):
    sys.exit("cleaned %r in %r commits, %r rows left, logged %r, want 4 in "
             "3, one row in each table and %r" % (
                 total, commit.call_count, rows, lines(log_warning), want))

earlier, blocked = sorted((new_secret(True), new_secret(True)))
repo.get_session().add(models.SecretACL(blocked, "read"))
for secret_id, row in (
        (blocked, models.SecretUserMetadatum("k", "v")),
        (blocked, models.SecretStoreMetadatum("key_id", "stored")),
        (earlier, models.SecretStoreMetadatum("key_id", "stored"))):
    row.secret_id = secret_id
    row.save(repo.get_session())
repo.commit()
deletes = []


@event.listens_for(Engine, "before_cursor_execute")
def _record_deletes(conn, cursor, statement, parameters, context, many):
    if statement.startswith("DELETE"):
        deletes.append(statement.split()[2])


def blocked_run(batch_size):
    try:
        clean.cleanup_all(threshold_date=cutoff, batch_size=batch_size)
    except db_exc.DBReferenceError:
        repo.rollback()
    else:
        sys.exit("a secret with an ACL row was cleaned")
    for model, secret_id in ((models.SecretUserMetadatum, blocked),
                             (models.SecretStoreMetadatum, blocked),
                             (models.SecretStoreMetadatum, earlier)):
        if not repo.get_session().query(model).filter_by(
                secret_id=secret_id).count():
            sys.exit("the blocked run with batch size %d deleted the %s of "
                     "the %s secret" % (
                         batch_size, model.__name__,
                         "blocked" if secret_id == blocked else "earlier"))


with mock.patch.object(clean.LOG, "error") as log_error, \
        mock.patch.object(clean.LOG, "warning") as log_warning:
    blocked_run(500)
want = ["Clean-up batch for Secret/no-Order cannot delete 1 Secret entries "
        "that secret_acls.secret_id still references: %s" % blocked]
if (lines(log_error), lines(log_warning), deletes) != (
        want, [], ["secrets"]):
    sys.exit("the blocked run logged %r and %r and deleted from %r, want %r, "
             "no WARNING and only secrets" % (
                 lines(log_error), lines(log_warning), deletes, want))
blocked_run(1)' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "live rows go with their soft-deleted secret, and a blocked secret is named" "0" "$exit_code"
}

# --- Run all tests ---
echo "=== barbican container verification tests ==="
echo "Image: $IMAGE"
echo ""
test_barbican_manage_version
echo ""
test_barbican_status_help
echo ""
test_barbican_importable
echo ""
test_vault_backend_loadable
echo ""
test_wsgi_module_resolvable
echo ""
test_runs_as_openstack_user
echo ""
test_no_build_tools_in_final_image
echo ""
test_uwsgi_runnable
echo ""
test_db_clean_retry_patch_applied
echo ""
test_vault_index_patch_applied
echo ""
test_secret_metadata_retry_patch_applied
echo ""
test_no_body_on_204_patch_applied
echo ""
test_db_clean_batch_options_patch_applied
echo ""
test_request_session_cleared_patch_applied
echo ""
test_db_clean_dependents_patch_applied
echo ""
test_secret_lock_patch_applied
echo ""
test_db_clean_live_dependents_patch_applied
echo ""
echo "=== Results: $PASS passed, $FAIL failed ==="

if [ "$FAIL" -gt 0 ]; then
  exit 1
fi
