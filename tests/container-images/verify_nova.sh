#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify nova container image meets requirements
# Usage: bash tests/container-images/verify_nova.sh [image_name]
# Default image: c5c3/nova:33.0.0
# Requires: Docker daemon running

set -euo pipefail

IMAGE="${1:-c5c3/nova:33.0.0}"

PASS=0
FAIL=0

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=tests/lib/assertions.sh
source "$SCRIPT_DIR/../lib/assertions.sh"
# shellcheck source=tests/lib/build_tools.sh
source "$SCRIPT_DIR/../lib/build_tools.sh"
# shellcheck source=tests/lib/castellan.sh
source "$SCRIPT_DIR/../lib/castellan.sh"
# shellcheck source=tests/lib/pymemcache.sh
source "$SCRIPT_DIR/../lib/pymemcache.sh"
# shellcheck source=tests/lib/uwsgi.sh
source "$SCRIPT_DIR/../lib/uwsgi.sh"

# Runs a Python snippet in the image with its stderr merged into its stdout
# inside the container. docker run copies the two streams separately and
# keeps no order between them, so a warning written before a check's result
# can arrive after it. The checks that read their result from the last line
# run through this.
run_python_in_image() {
  docker run --rm "$IMAGE" sh -c 'exec "$@" 2>&1' sh \
    /var/lib/openstack/bin/python -c "$1"
}

# --- Test 1: nova-manage console script runs ---
test_nova_manage_version() {
  echo "Test: nova-manage --version succeeds"
  # Prints the version of the tag the image was built from (32.0.0 or
  # 33.0.0), which pbr writes into the package metadata at install time.
  # Plain --version reads no configuration file and opens no database, so it
  # proves the console script uv generated is runnable.
  local version_output exit_code=0
  version_output=$(docker run --rm "$IMAGE" nova-manage --version 2>&1) || exit_code=$?

  assert_eq "nova-manage --version exits 0" "0" "$exit_code"
  assert_not_empty "version output is non-empty" "$version_output"
}

# --- Test 2: nova-status console script runs ---
test_nova_status_help() {
  echo "Test: nova-status --help succeeds"
  # Plain --help needs no config and no database, so it proves a second
  # console script uv generated is runnable.
  local help_output exit_code=0
  help_output=$(docker run --rm "$IMAGE" nova-status --help 2>&1) || exit_code=$?

  assert_eq "nova-status --help exits 0" "0" "$exit_code"
  assert_not_empty "help output is non-empty" "$help_output"
}

# --- Test 3: nova is importable ---
test_nova_importable() {
  echo "Test: nova imports cleanly"
  local exit_code=0
  docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "import nova" > /dev/null 2>&1 || exit_code=$?

  assert_eq "import nova exits 0" "0" "$exit_code"
}

# --- Test 4: the driver and proxy libraries are importable ---
test_driver_libraries_importable() {
  echo "Test: the driver and proxy libraries import cleanly"
  # The fake driver the CI fixture of #1018 runs, the port-plugging and volume
  # libraries os-vif and os-brick, the websocket proxy websockify behind
  # nova-novncproxy, privsep and the unified-limits client. They arrive as
  # transitive requirements pinned in upper-constraints, so nothing else in
  # this image would notice if a constraint bump dropped one of them.
  # Stderr is echoed on failure so the module that went missing is named
  # rather than collapsed into a bare exit code over six imports.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    "import nova.virt.fake, os_vif, os_brick, websockify, oslo_privsep, oslo_limit" \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "import of the driver and proxy libraries exits 0" "0" "$exit_code"

  # The libvirt binding is absent by design (#1014 D14): the control-plane
  # roles run no hypervisor, and the fake driver imports without it. An image
  # that grew libvirt-python through a requirement change carries a compiled
  # binding and the libvirt0 library nothing in this image needs.
  exit_code=0
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "import libvirt" 2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -ne 0 ] || echo "    $err"

  assert_nonzero_exit "import libvirt fails" "$exit_code"
  assert_contains "the libvirt binding is absent" "$err" "ModuleNotFoundError"
}

# --- Test 5: the uWSGI module paths and their application symbols resolve ---
test_wsgi_modules_resolvable() {
  echo "Test: nova.wsgi.osapi_compute and nova.wsgi.metadata bind application"
  # The nova-operator launches uWSGI with --module
  # nova.wsgi.osapi_compute:application for the compute API and --module
  # nova.wsgi.metadata:application for the metadata API, so both module paths
  # and both application symbols have to exist in the image. Resolve the
  # module spec instead of importing it: both modules build the application at
  # import time through wsgi_app.init_application, which reads the
  # configuration the operator passes through OS_NOVA_CONFIG_DIR and
  # OS_NOVA_CONFIG_FILES and raises ConfigFilesNotFoundError in a bare image.
  # At 33.0.0 both also call monkey_patch.patch(backend="threading") at import
  # (#1015 section (a.1)). find_spec answers half the question this test asks,
  # whether the module path handed to uWSGI resolves, without running
  # module-level code, so do not simplify it into a plain import.
  # find_spec imports the parent packages of a dotted name and raises
  # ModuleNotFoundError when one is missing, so that case is folded into the
  # same `does not resolve` exit.
  # ast.parse over the module source answers the other half without executing
  # it either. Both pinned tags open with an `application = None` sentinel and
  # rebind it only inside `with lock:` and `if application is None:`, so the
  # direct children of the module node are not enough: the walk has to reach
  # into nested statement bodies (`with`, `if`, `try`), and a tree whose only
  # binding is that sentinel has to be rejected. It stops at every scope
  # boundary though (FunctionDef, AsyncFunctionDef, ClassDef, Lambda), because
  # uWSGI looks `application` up as a module global and a binding in a nested
  # scope is a different symbol. Were a partial upstream restructure to move
  # the lock block into a helper and leave the sentinel behind, counting that
  # helper's assignment would ship an image where uWSGI binds `application` to
  # None and every request to that API fails.
  # Stderr is captured rather than discarded, so an unresolvable module and a
  # renamed symbol do not collapse into the same bare exit code.
  local module exit_code err

  for module in nova.wsgi.osapi_compute nova.wsgi.metadata; do
    exit_code=0
    err=$(docker run --rm "$IMAGE" \
      /var/lib/openstack/bin/python -c \
      'import ast, importlib.util, sys
module = sys.argv[1]
try:
    spec = importlib.util.find_spec(module)
except ModuleNotFoundError:
    spec = None
if spec is None or spec.origin is None:
    sys.exit(f"{module} does not resolve to a module file")
tree = ast.parse(open(spec.origin).read())
nested = {id(c) for n in ast.walk(tree)
          if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef, ast.Lambda))
          for c in ast.walk(n) if c is not n}
bindings = [n for n in ast.walk(tree)
            if isinstance(n, ast.Assign) and id(n) not in nested
            for t in n.targets if isinstance(t, ast.Name) and t.id == "application"]
if not bindings:
    sys.exit(f"{module} binds no module-level application")
if all(isinstance(b.value, ast.Constant) and b.value.value is None for b in bindings):
    sys.exit(f"{module} only binds application = None at module level")' \
      "$module" 2>&1 > /dev/null) || exit_code=$?
    [ "$exit_code" -eq 0 ] || echo "    $err"

    assert_eq "$module resolves and binds application" "0" "$exit_code"
  done
}

# --- Test 6: the shipped package data files are present ---
test_package_data_files_shipped() {
  echo "Test: the package data files ship in the image"
  # The data files the package declares (data_files in setup.cfg at 32.0.0,
  # [tool.setuptools.data-files] in pyproject.toml at 33.0.0). Nothing in
  # images/nova/image.nix copies etc/nova/ by hand, so a tag that drops the
  # data-file declaration fails here instead of at container start. The
  # nova-operator (#1017) points api_paste_config and rootwrap_config at
  # these absolute paths.
  # One container checks the three files and prints the ones that are absent.
  local missing

  missing=$(docker run --rm "$IMAGE" sh -c \
    'for file; do test -f "$file" || echo "$file"; done' sh \
    /var/lib/openstack/etc/nova/api-paste.ini \
    /var/lib/openstack/etc/nova/rootwrap.conf \
    /var/lib/openstack/etc/nova/rootwrap.d/compute.filters 2>&1) ||
    missing="docker run failed: $missing"

  assert_eq "the three package data files are present" "" "$missing"
}

# --- Test 7: the console scripts ship and run ---
test_console_scripts() {
  echo "Test: the console scripts ship and run"
  # The eleven entry points uv generates from [console_scripts] of setup.cfg
  # at 32.0.0 and [project.scripts] of pyproject.toml at 33.0.0. A tag or a
  # constraint bump that renames one of them fails here instead of at
  # container start. One container checks all eleven and prints the names
  # that are absent or not executable.
  local name err exit_code missing

  missing=$(docker run --rm "$IMAGE" sh -c \
    'for name; do test -x "/var/lib/openstack/bin/$name" || echo "$name"; done' sh \
    nova-compute nova-conductor nova-manage nova-novncproxy \
    nova-policy nova-rootwrap nova-rootwrap-daemon nova-scheduler \
    nova-serialproxy nova-spicehtml5proxy nova-status 2>&1) ||
    missing="docker run failed: $missing"

  assert_eq "the eleven console scripts are present and executable" "" "$missing"

  # The four processes the nova-operator (#1017) and the #1018 fixture start
  # from a console script rather than through the uWSGI module paths of test
  # 5. --help is what makes the check reach past the wrapper: oslo.config
  # answers it inside argparse and exits 0 before any configuration file is
  # read, so the script has to import its entry-point target first. A wrapper
  # uv still generates after a constraint bump drops a transitive import dies
  # with ModuleNotFoundError here instead of at container start. Stderr is
  # echoed on failure so the missing module is named rather than collapsed
  # into a bare exit code.
  for name in nova-scheduler nova-conductor nova-novncproxy nova-compute; do
    exit_code=0
    err=$(docker run --rm "$IMAGE" "/var/lib/openstack/bin/$name" --help 2>&1 >/dev/null) || exit_code=$?
    [ "$exit_code" -eq 0 ] || echo "    $err"

    assert_eq "$name --help exits 0" "0" "$exit_code"
  done
}

# --- Test 8: the noVNC console assets ship at the pinned version ---
test_novnc_assets() {
  echo "Test: the noVNC assets ship readable at the pinned version"
  # What nova-novncproxy serves from /usr/share/novnc. vnc_lite.html is the
  # page `[vnc] novncproxy_base_url` names (#1014 D8) and imports core/rfb.js;
  # vnc.html loads app/ui.js, which reads defaults.json and mandatory.json.
  local exit_code missing pinned="" shipped=""

  # The proxy reads these files as the openstack user, which is who a plain
  # `docker run` is; /usr/share/novnc links into the store, whose files are
  # world-readable. One container checks the six files and prints the ones
  # that are absent or unreadable.
  missing=$(docker run --rm "$IMAGE" sh -c \
    'for file; do test -f "$file" && test -r "$file" || echo "$file"; done' sh \
    /usr/share/novnc/vnc_lite.html \
    /usr/share/novnc/vnc.html \
    /usr/share/novnc/core/rfb.js \
    /usr/share/novnc/app/ui.js \
    /usr/share/novnc/defaults.json \
    /usr/share/novnc/mandatory.json 2>&1) ||
    missing="docker run failed: $missing"

  assert_eq "the noVNC files are present and readable by the service user" "" "$missing"

  # The version app/ui.js shows, against the version of images/nova/novnc.json
  # the Renovate customManager bumps. The build guard compares the same two
  # values while the source tree is still around; a content pin that slipped
  # past it, or an asset tree copied from elsewhere, fails here.
  pinned=$(jq -r '.version' "$SCRIPT_DIR/../../images/nova/novnc.json" 2>/dev/null || true)
  pinned="${pinned#v}"

  exit_code=0
  shipped=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    'import json; print(json.load(open("/usr/share/novnc/package.json"))["version"])' 2>&1) || exit_code=$?
  assert_eq "the noVNC package.json is readable" "0" "$exit_code"
  assert_eq "noVNC package.json version equals the novnc.json pin" \
    "$pinned" "$shipped"
}

# --- Test 9: the AMQP readiness probe answers ---
test_amqp_readiness_probe() {
  echo "Test: nova-amqp-ready answers about this container's connection"
  # The exec readiness probe of the nova-scheduler and nova-conductor
  # processes (#1014 D1), which report ready when a process of their container
  # holds a socket established to the broker port, the semantics of kolla's
  # healthcheck_port. The nova-operator (#1017) wires this path as
  # readinessProbe.exec.command, so the path is part of the contract.
  local output exit_code=0 mate waited hold_connection run_probe

  # The python source that puts an established connection to the broker port
  # into the container's own network namespace: a listener on the loopback
  # and a client socket connected to it, on HOLD_PORT or 5672. The listener
  # never accepts, so the process owns the client end alone: the server end
  # waits in the backlog without a descriptor and its row carries inode 0.
  # Both rows are in state 01, and only the client's carries the broker port
  # as its remote port, so a probe reading the local address of a row finds
  # no connection of its own here.
  hold_connection='import os, socket, sys
port = int(os.environ.get("HOLD_PORT", "5672"))
srv = socket.socket()
srv.bind(("127.0.0.1", port))
srv.listen(1)
cli = socket.create_connection(("127.0.0.1", port))
'
  # Runs the probe as a child of the process holding the connection and exits
  # with its status.
  run_probe='import subprocess
sys.exit(subprocess.run(["/var/lib/openstack/bin/nova-amqp-ready"]).returncode)'

  docker run --rm "$IMAGE" test -x /var/lib/openstack/bin/nova-amqp-ready || exit_code=$?
  assert_eq "nova-amqp-ready is present and executable" "0" "$exit_code"

  # A bare container holds no connection, so exit 1 with the "no established
  # connection" message is the answer here. The probe prints its message to
  # stdout, so only stdout is captured.
  exit_code=0
  output=$(docker run --rm "$IMAGE" nova-amqp-ready 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 1 without a broker" "1" "$exit_code"
  assert_contains "nova-amqp-ready names the default broker port" \
    "$output" "no established connection to broker port 5672"

  exit_code=0
  output=$(docker run --rm -e NOVA_AMQP_PORT=1 "$IMAGE" nova-amqp-ready 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 1 with NOVA_AMQP_PORT=1" "1" "$exit_code"
  assert_contains "nova-amqp-ready honours NOVA_AMQP_PORT" \
    "$output" "no established connection to broker port 1"

  # A NOVA_AMQP_PORT carrying a transport URL instead of a port number is a
  # one-line message on stderr, not a traceback that sends the reader looking
  # for a broken probe instead of a broken Secret key. The value stays out of
  # that message: the key this misconfiguration is confused with carries the
  # broker password, and kubelet copies an exec probe's output verbatim into
  # the Unhealthy event, which every principal that can read events in the
  # namespace can read.
  exit_code=0
  output=$(docker run --rm \
    -e NOVA_AMQP_PORT='rabbit://nova:s3cr3t@openstack-rabbitmq.openstack.svc:5672/' \
    "$IMAGE" nova-amqp-ready 2>&1 > /dev/null) || exit_code=$?
  assert_nonzero_exit "nova-amqp-ready refuses a malformed NOVA_AMQP_PORT" "$exit_code"
  assert_contains "nova-amqp-ready names the malformed NOVA_AMQP_PORT" \
    "$output" "NOVA_AMQP_PORT is not a port number"
  assert_not_contains "nova-amqp-ready does not echo the malformed value" \
    "$output" "s3cr3t"
  assert_not_contains "nova-amqp-ready prints no traceback" "$output" "Traceback"

  # A number that is not a port is the same misconfiguration: an unset int32
  # field of the nova-operator's CR renders as 0, and no connection table row
  # can carry that remote port. Without the range check the pods stay NotReady
  # for the life of the deployment printing the message a broker outage
  # prints, which sends the reader to RabbitMQ instead of the Secret.
  exit_code=0
  output=$(docker run --rm -e NOVA_AMQP_PORT=0 "$IMAGE" \
    nova-amqp-ready 2>&1 > /dev/null) || exit_code=$?
  assert_nonzero_exit "nova-amqp-ready refuses an out-of-range NOVA_AMQP_PORT" "$exit_code"
  assert_contains "nova-amqp-ready names the out-of-range NOVA_AMQP_PORT" \
    "$output" "NOVA_AMQP_PORT is not a port number"

  # The ready branch, which decides whether any nova pod ever goes Ready:
  # the probe runs as a child of the process holding the connection, so the
  # socket inode it matches is one of that container's own.
  exit_code=0
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    "${hold_connection}${run_probe}" 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 0 on an established connection" "0" "$exit_code"
  assert_contains "nova-amqp-ready names the connected broker port" \
    "$output" "established to broker port 5672"

  # The port compared is NOVA_AMQP_PORT, not a 5672 the probe carries itself.
  # A connection to 5671, the port of a TLS broker, counts with
  # NOVA_AMQP_PORT=5671, and a connection to 5672 does not.
  exit_code=0
  output=$(docker run --rm -e HOLD_PORT=5671 -e NOVA_AMQP_PORT=5671 "$IMAGE" \
    /var/lib/openstack/bin/python -c "${hold_connection}${run_probe}" \
    2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 0 on a connection to NOVA_AMQP_PORT=5671" "0" "$exit_code"
  assert_contains "nova-amqp-ready names the configured broker port" \
    "$output" "established to broker port 5671"

  exit_code=0
  output=$(docker run --rm -e NOVA_AMQP_PORT=5671 "$IMAGE" \
    /var/lib/openstack/bin/python -c "${hold_connection}${run_probe}" \
    2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 1 on a connection to 5672 with NOVA_AMQP_PORT=5671" \
    "1" "$exit_code"
  assert_contains "nova-amqp-ready reports no connection to port 5671" \
    "$output" "no established connection to broker port 5671"

  # A descriptor that vanishes mid-scan must cost its own entry, not every
  # remaining descriptor of that process, the broker socket among them:
  # nova-conductor closes descriptors constantly and every probe cycle can race
  # one. os.listdir on /proc/<pid>/fd lists the descriptor of the listing
  # itself, which is closed again by the time readlink reaches it, so freeing a
  # lower descriptor first puts that stale entry ahead of the socket. Running
  # the probe inside the holder is what puts it in the process that holds the
  # connection.
  exit_code=0
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    "import runpy
dummy = open(\"/etc/hostname\")
${hold_connection}dummy.close()
try:
    runpy.run_path(\"/var/lib/openstack/bin/nova-amqp-ready\", run_name=\"__main__\")
except SystemExit as exc:
    sys.exit(exc.code)" 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready scans past a vanished descriptor" "0" "$exit_code"
  assert_contains "nova-amqp-ready still finds the socket behind it" \
    "$output" "established to broker port 5672"

  # A namespace-mate's connection is not this container's. /proc/net/tcp* is
  # scoped to the network namespace, which every container of a pod shares,
  # so a container joined to it reads the row in state 01 while holding none
  # of the sockets behind it. A pod-mate holding its own broker connection
  # would otherwise answer for this container.
  mate=$(docker run --rm -d "$IMAGE" /var/lib/openstack/bin/python -c \
    "${hold_connection}import time
print(\"holding\", flush=True)
time.sleep(120)")
  waited=0
  while ! docker logs "$mate" 2>/dev/null | grep holding >/dev/null; do
    sleep 0.1
    waited=$((waited + 1))
    if [ "$waited" -gt 100 ]; then
      echo "    the connection holder did not report within 10s"
      break
    fi
  done

  # The control for the two checks below: the joined namespace shows the
  # mate's row in state 01 to the broker port (1628 is 5672 in hex). Without
  # it both would also pass against a mate that never got to hold its
  # connection, and could not tell a probe that filtered the row out from one
  # that never saw it.
  exit_code=0
  docker run --rm --network "container:$mate" "$IMAGE" /var/lib/openstack/bin/python -c \
    'import sys
rows = [r.split() for r in open("/proc/net/tcp").read().splitlines()[1:]]
sys.exit(0 if any(f[3] == "01" and f[2].endswith(":1628") for f in rows) else 1)' \
    || exit_code=$?
  assert_eq "the joined namespace shows the mate's established broker row" "0" "$exit_code"

  exit_code=0
  output=$(docker run --rm --network "container:$mate" "$IMAGE" \
    nova-amqp-ready 2>/dev/null) || exit_code=$?
  assert_eq "nova-amqp-ready exits 1 on a namespace-mate's connection" "1" "$exit_code"
  assert_contains "nova-amqp-ready does not adopt the mate's connection" \
    "$output" "no established connection to broker port 5672"

  # That isolation is not owed by the pod spec. Under
  # shareProcessNamespace: true the mate's processes are listed in /proc, and
  # the probe still answers "not ready" because it counts only the processes
  # sharing its mount namespace, which a container keeps to itself either
  # way. --pid container:<mate> shares the PID namespace and not the mount
  # namespace, the same split that pod field produces.
  exit_code=0
  output=$(docker run --rm --network "container:$mate" --pid "container:$mate" \
    "$IMAGE" nova-amqp-ready 2>/dev/null) || exit_code=$?
  docker rm -f "$mate" > /dev/null 2>&1 || true
  assert_eq "nova-amqp-ready exits 1 under a shared PID namespace" "1" "$exit_code"
  assert_contains "nova-amqp-ready does not adopt the mate's connection under a shared PID namespace" \
    "$output" "no established connection to broker port 5672"
}

# --- Test 10: the runtime wiring of the image ---
test_runtime_wiring() {
  echo "Test: the runtime tools are wired"
  local version exit_code=0

  # uwsgi serves the API and the metadata service, so a uwsgi that prints its
  # version proves the venv's uwsgi starts.
  version=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/uwsgi --version 2>&1) || exit_code=$?
  assert_eq "uwsgi --version exits 0" "0" "$exit_code"
  assert_not_empty "uwsgi version output is non-empty" "$version"
  assert_uwsgi_imports nova
  assert_uwsgi_graceful_shutdown
  assert_uwsgi_max_fd

  # No qemu-utils. The control-plane roles convert no images (#1014 D14), and
  # an image that grew the conversion tooling grew a compute-side dependency
  # the nova-operator never uses.
  # "command" is a shell builtin, so the probe runs in sh.
  exit_code=0
  docker run --rm "$IMAGE" sh -c 'command -v qemu-img' > /dev/null 2>&1 || exit_code=$?
  assert_nonzero_exit "qemu-img not found" "$exit_code"

  # sudo. The image ships it and carries no sudoers entry for the service
  # user (nix/lib/service-image.nix), so sudo is present and unusable. nova-rootwrap is a
  # compute-side tool. A passing `sudo -n true` would mean the image grew a
  # sudoers entry and the restricted posture no longer holds.
  exit_code=0
  docker run --rm "$IMAGE" sudo --version > /dev/null 2>&1 || exit_code=$?
  assert_eq "sudo --version exits 0" "0" "$exit_code"

  exit_code=0
  docker run --rm "$IMAGE" sudo -n true > /dev/null 2>&1 || exit_code=$?
  assert_nonzero_exit "sudo -n true is refused" "$exit_code"
}

# --- Test 11: runs as openstack user ---
test_runs_as_openstack_user() {
  echo "Test: container runs as openstack user"
  local whoami_output exit_code=0
  whoami_output=$(docker run --rm "$IMAGE" whoami 2>&1) || exit_code=$?

  assert_eq "whoami exits 0" "0" "$exit_code"
  assert_eq "whoami outputs openstack" "openstack" "$whoami_output"
}

# --- Test 12: no build tools in final image ---
test_no_build_tools_in_final_image() {
  echo "Test: no build tools in final image"
  assert_no_build_tools
}

# --- Test 13: the state directories ship empty and owned by 42424 ---
test_state_directories() {
  echo "Test: the state directories ship empty and owned by 42424"
  # /var/lib/nova is [DEFAULT] state_path, where a compute stores its node
  # identity. instances is instances_path, the default $state_path/instances,
  # and tmp is [oslo_concurrency] lock_path. Both have to exist, be empty and
  # be owned by 42424, the UID the container runs under. The nova-operator
  # (#1017) mounts an emptyDir over the tree, so this is the layout a plain
  # `docker run` gets.
  # One listing of the tree: the entries below /var/lib/nova, whether any of
  # them has an entry of its own, and the owning UIDs of /var/lib/nova and
  # every entry as a sorted set, so a directory the ownership step missed
  # shows up here instead of only on the one that is checked.
  local output exit_code=0 names nested owners
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    'import os
root = "/var/lib/nova"
names = sorted(n for n in os.listdir(root) if os.path.isdir(os.path.join(root, n)))
print(" ".join(names) + " ")
print(sum(len(os.listdir(os.path.join(root, n))) for n in os.listdir(root)))
paths = [root] + [os.path.join(root, n) for n in os.listdir(root)]
print(" ".join(sorted({str(os.stat(p).st_uid) for p in paths})) + " ")' 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $output"
  names=$(sed -n 1p <<<"$output")
  nested=$(sed -n 2p <<<"$output")
  owners=$(sed -n 3p <<<"$output")
  assert_eq "the two state directories are present" "instances tmp " "$names"
  assert_eq "the state directories are empty" "0" "$nested"
  assert_eq "the state tree is owned by 42424 alone" "42424 " "$owners"
}

# --- Test 14: nova creates an x509 keypair ---
test_x509_keypair() {
  echo "Test: nova creates an x509 keypair"
  # nova-api answers POST /os-keypairs with "type": "x509" by running
  # `openssl req` and `openssl pkcs12` (generate_winrm_x509_cert in
  # nova/crypto.py), and without openssl on the image's PATH every such
  # request fails with a 500 ("[Errno 2] No such file or directory:
  # 'openssl'"). Calling nova's own function runs both commands with the
  # arguments nova passes.
  local output exit_code=0
  output=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/python -c \
    'from nova import crypto
print(crypto.generate_winrm_x509_cert("verify")[1])' 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $(tail -n 1 <<<"$output")"

  assert_eq "generate_winrm_x509_cert exits 0" "0" "$exit_code"
  assert_contains "it returns a PEM certificate" "$output" "-----BEGIN CERTIFICATE-----"
}

# --- Test 15: [cache] socket_timeout bounds the pymemcache client ---
test_pymemcache_backend_bounded() {
  echo "Test: [cache] socket_timeout bounds the pymemcache client and errors are misses"
  # nova-api, nova-metadata and nova-conductor read [cache] through this
  # client.
  assert_pymemcache_backend_bounded
}

# --- Test 16: a failed local delete leaves no DELETING behind ---
test_failed_local_delete_clears_task_state() {
  echo "Test: a local delete that fails leaves the server deletable"
  # patches/nova/<release>/0001-do-not-leave-deleting-behind-when-a-server-delete-fails.patch.
  # API._delete runs with the compute service down and _local_delete failing
  # as it does when Placement is down. Without the patch the server keeps
  # DELETING, and the API ignores every later delete once the service is up.
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from nova.compute import api
from nova import exception
from nova import objects

objects.register_all()
compute_api = api.API.__new__(api.API)
compute_api.servicegroup_api = mock.Mock()
compute_api.servicegroup_api.service_is_up.return_value = False
compute_api._local_delete = mock.Mock(side_effect=exception.AllocationDeleteFailed(
    consumer_uuid="u", error="placement is down"))
instance = mock.MagicMock(host="h", vm_state="error", task_state=None, uuid="u",
                          disable_terminate=False)
instance.update.side_effect = lambda attrs: setattr(instance, "task_state", attrs["task_state"])
with mock.patch("nova.objects.BlockDeviceMappingList.get_by_instance_uuid"), \
        mock.patch("nova.objects.Service.get_by_compute_host"), \
        mock.patch("nova.objects.InstanceMapping.get_by_instance_uuid"), \
        mock.patch("nova.context.target_cell"), \
        mock.patch("nova.compute.utils.may_have_ports_or_volumes", return_value=True):
    try:
        api.API._delete(compute_api, mock.MagicMock(), instance, "delete", mock.Mock(),
                        task_state="deleting")
    except exception.AllocationDeleteFailed:
        print(instance.task_state)' 2>&1) || exit_code=$?
  assert_eq "the driven delete exits 0" "0" "$exit_code"
  # The last line alone: an image may warn on stderr at import, as 2026.2 does
  # about eventlet.
  assert_eq "a failed local delete clears the task state" "None" "${output##*$'\n'}"
}

# --- Test 17: a failed attach or detach cleans up after itself ---
test_failed_attach_and_detach_clean_up() {
  echo "Test: a failed volume attach deletes its attachment, a failed detach rolls back"
  # patches/nova/<release>/0002-clean-up-after-a-failed-volume-attach-or-detach.patch.
  # Cinder answers the first call of each cleanup with a 500 or a refused
  # connection, as it does without its database: the compute's attach
  # rollback, the conductor's after a failed cast, and the compute's detach
  # that failed on its first Cinder call. Without the patch the compute gives
  # up after one delete, the conductor never deletes, and nothing rolls the
  # detaching status back, so the volume stays reserved, attaching or
  # detaching.
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from cinderclient import exceptions as cinder_exception
from nova.compute import manager
from nova.conductor import manager as conductor_manager
from nova import exception
from nova import objects

objects.register_all()
compute_volume_api = mock.Mock()
compute_volume_api.attachment_delete.side_effect = [
    cinder_exception.ClientException(500), None]
compute_volume_api.roll_detaching.side_effect = [
    exception.CinderConnectionFailed(reason="refused"), None]
compute = manager.ComputeManager.__new__(manager.ComputeManager)
compute.volume_api = compute_volume_api
compute.driver = mock.Mock()
compute.host = "h"
compute._notify_about_instance_usage = mock.Mock()
compute._detach_volume = mock.Mock(side_effect=RuntimeError("detach failed"))
bdm = mock.MagicMock(volume_id="v")
bdm.__getitem__.side_effect = {"attachment_id": "a", "mount_device": "/dev/vdb"}.__getitem__
bdm.attach.side_effect = RuntimeError("attach failed")

conductor_volume_api = mock.Mock()
conductor_volume_api.attachment_create.return_value = {"id": "a"}
conductor = conductor_manager.ComputeTaskManager.__new__(
    conductor_manager.ComputeTaskManager)
conductor.volume_api = conductor_volume_api
conductor.compute_rpcapi = mock.Mock()
conductor.compute_rpcapi.attach_volume.side_effect = RuntimeError("cast failed")
volume_bdm = objects.BlockDeviceMapping(id=1, volume_id="v", instance_uuid="u",
                                        attachment_id=None, device_name="/dev/vdb")
conductor._create_volume_bdm = mock.Mock(return_value=volume_bdm)
volume = {"id": "v", "multiattach": False}
detach = manager.ComputeManager.detach_volume
while hasattr(detach, "__wrapped__"):
    detach = detach.__wrapped__
with mock.patch("time.sleep"), \
        mock.patch("nova.compute.utils.notify_about_volume_attach_detach"), \
        mock.patch("nova.objects.InstanceAction.action_start"), \
        mock.patch("nova.objects.BlockDeviceMapping.get_by_volume_and_instance"), \
        mock.patch.object(volume_bdm, "save"), \
        mock.patch.object(volume_bdm, "destroy"):
    for call in (lambda: compute._attach_volume(mock.MagicMock(), mock.MagicMock(), bdm),
                 lambda: conductor_manager.ComputeTaskManager.attach_volume.__wrapped__(
                     conductor, mock.MagicMock(), mock.MagicMock(uuid="u"), volume,
                     None, None, None),
                 lambda: detach(compute, mock.MagicMock(), "v",
                                mock.MagicMock(uuid="u"), "a")):
        try:
            call()
        except RuntimeError:
            pass
print(compute_volume_api.attachment_delete.call_count,
      conductor_volume_api.attachment_delete.call_count,
      compute_volume_api.roll_detaching.call_count)' 2>&1) || exit_code=$?
  assert_eq "the driven attaches and the detach exit 0" "0" "$exit_code"
  # Two deletes and two rollbacks in the compute, the first of each failed;
  # one delete in the conductor.
  assert_eq "a failed attach deletes its attachment, a failed detach rolls back" "2 1 2" "${output##*$'\n'}"
}

# --- Test 18: a failed delete outlasts a lost database ---
test_failed_delete_survives_a_lost_database() {
  echo "Test: a failed delete sets ERROR and clears the task state after a lost database"
  # patches/nova/<release>/0003-retry-the-error-state-of-a-failed-delete-when-the-database-is-lost.patch.
  # The delete fails on the compute, and nova-conductor answers the first
  # write of the ERROR state with a lost database. Without the patch the
  # RemoteError replaces the delete's error and the server keeps deleting:
  # the published image prints "RemoteError error deleting 1".
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

import oslo_messaging
from nova.compute import manager
from nova import objects

objects.register_all()
compute = manager.ComputeManager.__new__(manager.ComputeManager)
compute._delete_instance = mock.Mock(side_effect=RuntimeError("delete failed"))
instance = objects.Instance(uuid="0b7a4d55-3c1e-4f0e-9a8b-5d2c6e1f7a90",
                            vm_state="active", task_state="deleting")
terminate = manager.ComputeManager.terminate_instance
while hasattr(terminate, "__wrapped__"):
    terminate = terminate.__wrapped__
with mock.patch("time.sleep"), \
        mock.patch.object(objects.Instance, "save", side_effect=[
            oslo_messaging.RemoteError("DBConnectionError", "gone", ""),
            None]) as save:
    try:
        terminate(compute, mock.MagicMock(), instance, [])
    except Exception as exc:
        print(type(exc).__name__, instance.vm_state, instance.task_state,
              save.call_count)' 2>&1) || exit_code=$?
  assert_eq "the driven delete exits 0" "0" "$exit_code"
  # The delete's own error goes out after the failed write and its retry.
  assert_eq "a failed delete outlasts a lost database" "RuntimeError error None 2" "${output##*$'\n'}"
}

# --- Test 19: nova-compute waits for Keystone and Placement at start ---
test_start_waits_for_keystone_and_placement() {
  echo "Test: ComputeManager() waits out a refused Keystone and a Placement without versions"
  # patches/nova/<release>/0004-wait-for-keystone-and-placement-while-nova-compute-starts.patch.
  # The first creation of the Placement client meets a refused Keystone, the
  # second a Placement that answers no version, and the third succeeds.
  # Without the patch the first error ends the construction, as it ends
  # nova-compute: the published image prints "ConnectFailure 1".
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from keystoneauth1 import exceptions as ks_exc
from openstack import exceptions as sdk_exc
import nova.conf
from nova.compute import manager
from nova import objects
from nova import rpc

objects.register_all()
nova.conf.CONF([], project="nova")
nova.conf.CONF.set_override("compute_driver", "fake.FakeDriver")
client = mock.Mock(name="client")
with mock.patch("time.sleep"), \
        mock.patch.object(rpc, "get_client"), \
        mock.patch.object(rpc, "get_notifier"), \
        mock.patch.object(rpc, "get_versioned_notifier"), \
        mock.patch("nova.scheduler.client.report.SchedulerReportClient",
                   side_effect=[ks_exc.ConnectFailure("refused"),
                                sdk_exc.NotSupported("no versions"),
                                client]) as create:
    try:
        compute = manager.ComputeManager()
        print(compute.reportclient is client,
              compute.rt.reportclient is client, create.call_count)
    except Exception as exc:
        print(type(exc).__name__, create.call_count)' 2>&1) || exit_code=$?
  assert_eq "the driven start exits 0" "0" "$exit_code"
  # The manager and its resource tracker share the client of the third attempt.
  assert_eq "nova-compute waits for Keystone and Placement" "True True 3" "${output##*$'\n'}"
}

# --- Test 20: a failed start clears its task state after a lost database ---
test_failed_start_reverts_task_state_after_a_lost_database() {
  echo "Test: reverts_task_state retries the revert of a failed start after a lost database"
  # patches/nova/<release>/0005-retry-the-revert-of-the-task-state-when-the-database-is-lost.patch.
  # start_instance fails on its first read through nova-conductor, and the
  # revert of the task state meets the lost database twice before it
  # persists. set_admin_password, an RPC call, still reverts once. Without
  # the patch every revert is a single write and the server keeps
  # powering-on: the published image prints "RemoteError 1 RuntimeError 1".
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

import oslo_messaging
from nova.compute import manager
from nova import objects
from nova import safe_utils

objects.register_all()
compute = manager.ComputeManager.__new__(manager.ComputeManager)
compute._update_resource_tracker = mock.Mock()
compute._notify_about_instance_usage = mock.Mock(
    side_effect=oslo_messaging.RemoteError("DBConnectionError", "gone", ""))


def set_admin_password(self, context, instance, new_pass):
    raise RuntimeError("call failed")


start = safe_utils.get_wrapped_function(manager.ComputeManager.start_instance)
result = []
for function, args in ((start, ()), (set_admin_password, ("secret",))):
    instance = objects.Instance(uuid="5e0c1a7b-2d4f-4c3e-8b6a-9f1d2e3c4b5a",
                                vm_state="stopped", task_state="powering-on")
    lost = oslo_messaging.RemoteError("DBConnectionError", "gone", "")
    with mock.patch("time.sleep"), \
            mock.patch.object(objects.Instance, "save",
                              side_effect=[lost, lost, None]) as save:
        try:
            manager.reverts_task_state(function)(
                compute, mock.MagicMock(), instance, *args)
        except Exception as exc:
            result += [type(exc).__name__, str(save.call_count)]
print(" ".join(result))' 2>&1) || exit_code=$?
  assert_eq "the driven start and password change exit 0" "0" "$exit_code"
  # The start's revert persists on its third write; the RPC call keeps one.
  assert_eq "a failed start reverts its task state after a lost database" "RemoteError 3 RuntimeError 1" "${output##*$'\n'}"
}

# --- Test 21: [barbican] timeout bounds castellan's session ---
test_castellan_barbican_session_bounded() {
  echo "Test: [barbican] timeout bounds the session castellan reads keys through"
  # The nova-operator renders [barbican] timeout = 60 into nova.conf, and
  # every nova process loads its key manager from the castellan this image
  # carries. verify_nova_compute.sh runs the same check for the compute.
  assert_castellan_barbican_session_bounded
}

# --- Run all tests ---
echo "=== nova container verification tests ==="
echo "Image: $IMAGE"
echo ""
test_nova_manage_version
echo ""
test_nova_status_help
echo ""
test_nova_importable
echo ""
test_driver_libraries_importable
echo ""
test_wsgi_modules_resolvable
echo ""
test_package_data_files_shipped
echo ""
test_console_scripts
echo ""
test_novnc_assets
echo ""
test_amqp_readiness_probe
echo ""
test_runtime_wiring
echo ""
test_runs_as_openstack_user
echo ""
test_no_build_tools_in_final_image
echo ""
test_state_directories
echo ""
test_x509_keypair
echo ""
test_pymemcache_backend_bounded
echo ""
test_failed_local_delete_clears_task_state
echo ""
test_failed_attach_and_detach_clean_up
echo ""
test_failed_delete_survives_a_lost_database
echo ""
test_start_waits_for_keystone_and_placement
echo ""
test_failed_start_reverts_task_state_after_a_lost_database
echo ""
test_castellan_barbican_session_bounded
echo ""
echo "=== Results: $PASS passed, $FAIL failed ==="

if [ "$FAIL" -gt 0 ]; then
  exit 1
fi
