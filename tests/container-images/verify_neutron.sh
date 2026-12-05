#!/bin/bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify neutron container image meets requirements
# Usage: bash tests/container-images/verify_neutron.sh [image_name]
# Default image: c5c3/neutron:28.0.1
# Requires: Docker daemon running

set -euo pipefail

IMAGE="${1:-c5c3/neutron:28.0.1}"

PASS=0
FAIL=0

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=tests/lib/assertions.sh
source "$SCRIPT_DIR/../lib/assertions.sh"
# shellcheck source=tests/lib/build_tools.sh
source "$SCRIPT_DIR/../lib/build_tools.sh"
# shellcheck source=tests/lib/uwsgi.sh
source "$SCRIPT_DIR/../lib/uwsgi.sh"

# run_python_in_image runs a Python program with the image's venv and prints
# its stdout and stderr together.
run_python_in_image() {
  docker run --rm "$IMAGE" sh -c 'exec "$@" 2>&1' sh \
    /var/lib/openstack/bin/python -c "$1"
}

# bgp_patches_expected reports whether the image is a neutron 29 one, the
# first release that has the ovn-bgp agent extension and with it the three
# patches/neutron/2026.2 patches the tests below drive. An image of an older
# release carries neither, and its tests print a SKIP instead.
bgp_patches_expected() {
  local version
  version=$(run_python_in_image \
    'import importlib.metadata as m; print(m.version("neutron"))' | tail -n 1) || version=""
  [[ "$version" == 29.* ]]
}

# --- Test 1: neutron-db-manage console script runs ---
test_neutron_db_manage_help() {
  echo "Test: neutron-db-manage --help succeeds"
  # Proves the alembic console script uv generated is runnable. Plain --help
  # reads no configuration file and opens no database connection.
  local help_output exit_code=0
  help_output=$(docker run --rm "$IMAGE" neutron-db-manage --help 2>&1) || exit_code=$?

  assert_eq "neutron-db-manage --help exits 0" "0" "$exit_code"
  assert_not_empty "help output is non-empty" "$help_output"
}

# --- Test 2: neutron-status console script runs ---
test_neutron_status_help() {
  echo "Test: neutron-status --help succeeds"
  # Plain --help needs no config and no database, so it proves a second
  # console script uv generated is runnable.
  local help_output exit_code=0
  help_output=$(docker run --rm "$IMAGE" neutron-status --help 2>&1) || exit_code=$?

  assert_eq "neutron-status --help exits 0" "0" "$exit_code"
  assert_not_empty "help output is non-empty" "$help_output"
}

# --- Test 3: neutron is importable ---
test_neutron_importable() {
  echo "Test: neutron imports cleanly"
  local exit_code=0
  docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "import neutron" > /dev/null 2>&1 || exit_code=$?

  assert_eq "import neutron exits 0" "0" "$exit_code"
}

# --- Test 4: the OVSDB client libraries are importable ---
test_ovsdb_client_libraries_importable() {
  echo "Test: ovs and ovsdbapp import cleanly"
  # The pinned OVSDB client libraries the ML2/OVN mechanism driver and the
  # OVN maintenance worker talk to the OVN databases with. They arrive as
  # transitive requirements, so nothing else in this image would notice if a
  # constraint bump dropped one of them.
  local exit_code=0
  docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c "import ovs, ovsdbapp" > /dev/null 2>&1 || exit_code=$?

  assert_eq "import ovs, ovsdbapp exits 0" "0" "$exit_code"
}

# --- Test 5: the uWSGI module path and its application symbol resolve ---
test_wsgi_module_resolvable() {
  echo "Test: neutron.wsgi.api resolves and binds application"
  # The neutron-operator launches uWSGI with --module neutron.wsgi.api, so
  # the module path and the application symbol both have to exist in the
  # image. Resolve the module spec instead of importing it: importing
  # neutron.wsgi.api executes server.boot_server(api.api_server) at module
  # level (spike #901 (b.2)), which reads the configuration the operator
  # mounts and the bare image does not carry. find_spec answers half the
  # question this test asks, whether the module path handed to uWSGI
  # resolves, without running module-level code, so do not simplify it into
  # a plain import.
  # ast.parse over the module source answers the other half without
  # executing it either. Both pinned tags open with an `application = None`
  # sentinel and rebind it only inside `with lock:` and `if application is
  # None:`, so the direct children of the module node are not enough: the
  # walk has to reach into nested statement bodies (`with`, `if`, `try`),
  # and a tree whose only binding is that sentinel has to be rejected. It
  # stops at every scope boundary though (FunctionDef, AsyncFunctionDef,
  # ClassDef, Lambda), because uWSGI looks `application` up as a module
  # global and a binding in a nested scope is a different symbol. Were a
  # partial upstream restructure to move the lock block into a helper and
  # leave the sentinel behind, counting that helper's assignment would ship
  # an image where uWSGI binds `application` to None and every request to
  # the neutron API fails.
  # Stderr is captured rather than discarded, so an unresolvable module and
  # a renamed symbol do not collapse into the same bare exit code.
  local exit_code=0 err=""
  err=$(docker run --rm "$IMAGE" \
    /var/lib/openstack/bin/python -c \
    'import ast, importlib.util, sys
spec = importlib.util.find_spec("neutron.wsgi.api")
if spec is None or spec.origin is None:
    sys.exit("neutron.wsgi.api does not resolve to a module file")
tree = ast.parse(open(spec.origin).read())
nested = {id(c) for n in ast.walk(tree)
          if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef, ast.Lambda))
          for c in ast.walk(n) if c is not n}
bindings = [n for n in ast.walk(tree)
            if isinstance(n, ast.Assign) and id(n) not in nested
            for t in n.targets if isinstance(t, ast.Name) and t.id == "application"]
if not bindings:
    sys.exit("neutron.wsgi.api binds no module-level application")
if all(isinstance(b.value, ast.Constant) and b.value.value is None for b in bindings):
    sys.exit("neutron.wsgi.api only binds application = None at module level")' \
    2>&1 > /dev/null) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "    $err"

  assert_eq "neutron.wsgi.api resolves and binds application" "0" "$exit_code"
}

# --- Test 6: the shipped paste configuration is present ---
test_api_paste_shipped() {
  echo "Test: api-paste.ini ships in the image"
  # The package data file #904 relies on. The operator either points
  # [DEFAULT] api_paste_config at this path or mounts the file to
  # /etc/neutron/api-paste.ini, and both routes need it inside the image.
  local exit_code=0
  docker run --rm "$IMAGE" \
    test -f /var/lib/openstack/etc/neutron/api-paste.ini || exit_code=$?

  assert_eq "api-paste.ini is present" "0" "$exit_code"
}

# --- Test 7: the companion console scripts run ---
test_companion_scripts_runnable() {
  echo "Test: companion console scripts run"
  # The process inventory of Meta #898 (D7, D11, D12). Each of these runs as
  # its own process from its own console script instead of through the uWSGI
  # module path of test 5, so a script uv failed to generate stays invisible
  # to every other check here. --help is what makes the check reach past the
  # wrapper: oslo.config answers it inside argparse and exits 0 before any
  # configuration file is read, so the script has to import its entry-point
  # target first. A wrapper uv still generates after a constraint bump drops
  # a transitive import dies with ModuleNotFoundError here instead of at
  # container start. Stderr is echoed on failure so the missing module is
  # named rather than collapsed into a bare exit code.
  local script name err exit_code

  for script in /var/lib/openstack/bin/neutron-periodic-workers \
    /var/lib/openstack/bin/neutron-ovn-maintenance-worker \
    /var/lib/openstack/bin/neutron-ovn-metadata-agent \
    /var/lib/openstack/bin/neutron-ovn-db-sync-util; do
    exit_code=0
    err=$(docker run --rm "$IMAGE" "$script" --help 2>&1 >/dev/null) || exit_code=$?
    [ "$exit_code" -eq 0 ] || echo "    $err"
    name="$(basename "$script")"

    assert_eq "$name --help exits 0" "0" "$exit_code"
  done
}

# --- Test 8: the ovsdb-client binary is callable ---
test_ovsdb_client_binary() {
  echo "Test: ovsdb-client --version succeeds"
  # Proves openvswitch is on the image's PATH. neutron's pre_fork_initialize
  # shells out to `ovsdb-client transact` and dies with "[Errno 2] No such
  # file or directory: 'ovsdb-client'" when the binary is absent, which is a
  # startup failure of every API worker rather than a degraded feature.
  local version exit_code=0
  version=$(docker run --rm "$IMAGE" ovsdb-client --version 2>&1) || exit_code=$?

  assert_eq "ovsdb-client --version exits 0" "0" "$exit_code"
  assert_contains "ovsdb-client names Open vSwitch" "$version" "Open vSwitch"
}

# --- Test 9: the metadata agent's helper binaries are callable ---
test_metadata_agent_binaries() {
  echo "Test: haproxy, ip and sysctl run"
  # Proves haproxy, iproute2 and procps are on the image's PATH. The
  # neutron-ovn-metadata-agent spawns `haproxy -f <cfg>` per network through
  # `ip netns exec`, and runs `sysctl -w` through the same `ip netns exec` in
  # every namespace it creates (neutron/agent/linux/ip_lib.py,
  # IpNetnsCommand.add), so all three binaries have to resolve on PATH inside
  # this image. None is pulled in by the virtualenv.
  local output exit_code=0
  output=$(docker run --rm "$IMAGE" haproxy -v 2>&1) || exit_code=$?
  assert_eq "haproxy -v exits 0" "0" "$exit_code"
  assert_not_empty "haproxy version output is non-empty" "$output"

  exit_code=0
  output=$(docker run --rm "$IMAGE" ip -V 2>&1) || exit_code=$?
  assert_eq "ip -V exits 0" "0" "$exit_code"
  assert_not_empty "ip version output is non-empty" "$output"

  exit_code=0
  output=$(docker run --rm "$IMAGE" sysctl --version 2>&1) || exit_code=$?
  assert_eq "sysctl --version exits 0" "0" "$exit_code"
  assert_not_empty "sysctl version output is non-empty" "$output"
}

# --- Test 10: runs as openstack user ---
test_runs_as_openstack_user() {
  echo "Test: container runs as openstack user"
  local whoami_output exit_code=0
  whoami_output=$(docker run --rm "$IMAGE" whoami 2>&1) || exit_code=$?

  assert_eq "whoami exits 0" "0" "$exit_code"
  assert_eq "whoami outputs openstack" "openstack" "$whoami_output"
}

# --- Test 11: no build tools in final image ---
test_no_build_tools_in_final_image() {
  echo "Test: no build tools in final image"
  assert_no_build_tools
}

# --- Test 12: uwsgi is runnable (serves the neutron API at runtime) ---
test_uwsgi_runnable() {
  echo "Test: uwsgi --version succeeds"
  # Proves the venv's uwsgi, which links libpython3.12.so.1.0, starts.
  local version exit_code=0
  version=$(docker run --rm "$IMAGE" /var/lib/openstack/bin/uwsgi --version 2>&1) || exit_code=$?

  assert_eq "uwsgi --version exits 0" "0" "$exit_code"
  assert_not_empty "uwsgi version output is non-empty" "$version"
  assert_uwsgi_imports neutron
  assert_uwsgi_graceful_shutdown
  assert_uwsgi_max_fd
}

# --- Test 13: the binaries of the ovn-bgp agent extension are callable ---
test_ovn_agent_binaries() {
  echo "Test: neutron-ovn-agent, ovs-ofctl and ovs-vsctl run"
  # A NeutronMetadataAgent with spec.bgp runs neutron-ovn-agent in place of
  # neutron-ovn-metadata-agent. Its ovn-bgp extension writes the flows of the
  # BGP bridges through ovs-ofctl and reads them through ovs-vsctl
  # (neutron/agent/common/ovs_lib.py), so both have to resolve on PATH too.
  local output exit_code=0
  output=$(docker run --rm "$IMAGE" neutron-ovn-agent --help 2>&1) || exit_code=$?
  assert_eq "neutron-ovn-agent --help exits 0" "0" "$exit_code"
  assert_contains "neutron-ovn-agent prints its usage" "$output" "usage: neutron-ovn-agent"

  exit_code=0
  output=$(docker run --rm "$IMAGE" ovs-ofctl --version 2>&1) || exit_code=$?
  assert_eq "ovs-ofctl --version exits 0" "0" "$exit_code"
  assert_contains "ovs-ofctl names Open vSwitch" "$output" "Open vSwitch"

  exit_code=0
  output=$(docker run --rm "$IMAGE" ovs-vsctl --version 2>&1) || exit_code=$?
  assert_eq "ovs-vsctl --version exits 0" "0" "$exit_code"
  assert_contains "ovs-vsctl names Open vSwitch" "$output" "Open vSwitch"
}

# --- Test 14: a peer bridge in a VRF sends the VRF addresses to the host ---
test_bgp_patch_vrf_host_flows() {
  echo "Test: the host flows of a BGP peer bridge cover its VRF device's addresses"
  # patches/neutron/2026.2/0001-count-the-vrf-addresses-of-a-peer-bridge-as-host-addresses.patch.
  # br-fab1 is enslaved to the VRF device vrf-fabric, which holds the fabric
  # loopback 192.0.2.1 and 2001:db8::1; br-plain has no master. Without the
  # patch neither bridge sends an address of the VRF device to the host, and
  # the loopback stops answering once the flows are in.
  if ! bgp_patches_expected; then
    echo "  SKIP: the ovn-bgp patches exist for neutron 29 (2026.2) only"
    return
  fi
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from neutron.agent.linux import ip_lib
from neutron.agent.ovn.extensions.bgp import bridge


def devices_info(namespace, ifname=None, index=None):
    if ifname == "br-fab1":
        return [{"name": "br-fab1", "index": 7, "master_index": 5}]
    if ifname == "br-plain":
        return [{"name": "br-plain", "index": 8}]
    if index == 5:
        return [{"name": "vrf-fabric", "index": 5, "kind": "vrf"}]
    return []


def devices_with_ip(namespace=None, name=None, scope=None):
    if name == "vrf-fabric" and scope == "global":
        return [{"cidr": "192.0.2.1/32"}, {"cidr": "2001:db8::1/128"}]
    return []


mock.patch.object(bridge.ovs_lib, "OVSBridge").start()
mock.patch.object(ip_lib, "get_devices_info", side_effect=devices_info).start()
mock.patch.object(ip_lib, "get_devices_with_ip", side_effect=devices_with_ip).start()
for prop, value in (("nic_ofport", 1), ("patch_port_ofport", 2),
                    ("lrp_mac", "fa:16:3e:00:00:01")):
    mock.patch.object(bridge.BGPChassisBridge, prop, new_callable=mock.PropertyMock,
                      return_value=value).start()
for name in ("br-fab1", "br-plain"):
    flows = bridge.BGPChassisBridge(mock.Mock(hostdev_ips=[]), name)._get_flows_for_host_ips()
    hosts = [f.split("dst=")[1].split(" ")[0] for f in flows
             if "nw_dst=" in f or ("ipv6_dst=" in f and "fe80::" not in f)]
    print(name, " ".join(sorted(hosts)) or "-")' 2>&1) || exit_code=$?
  assert_eq "the driven flow computation exits 0" "0" "$exit_code"
  # The two result lines alone: an image may warn on stderr at import, as
  # 2026.2 does about eventlet.
  assert_contains "br-fab1 sends the VRF loopback to the host" \
    "$(grep '^br-fab1 ' <<< "$output")" "br-fab1 192.0.2.1 2001:db8::1"
  assert_contains "br-plain sends no VRF address to the host" \
    "$(grep '^br-plain ' <<< "$output")" "br-plain -"
}

test_bgp_patch_flow_resync() {
  echo "Test: the BGP bridge flows are re-applied when the bridge lost them"
  # patches/neutron/2026.2/0002-resync-the-bgp-bridge-flows-every-five-seconds.patch.
  # ovs-vswitchd keeps no flows across a restart and no OVSDB event tells the
  # extension, so without the patch a bridge stays at its default NORMAL flow
  # and the floating IP at 100% loss. The pass after the first bundle finds
  # the two flows in place and writes nothing; the next one finds the default
  # flow only and writes the bundle again. The extension's start hook runs
  # the resync every 5 seconds, once however often it is called.
  if ! bgp_patches_expected; then
    echo "  SKIP: the ovn-bgp patches exist for neutron 29 (2026.2) only"
    return
  fi
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from neutron.agent.ovn.extensions import bgp
from neutron.agent.ovn.extensions.bgp import bridge

flows = ["priority=10,in_port=1 actions=output:2",
         "priority=0 actions=NORMAL"]
dumps = iter([
    "NXST_FLOW reply (xid=0x4):\n priority=10,in_port=1 actions=output:2\n"
    " priority=0 actions=NORMAL\n",
    "NXST_FLOW reply (xid=0x4):\n priority=0 actions=NORMAL\n",
])
bundles = []


def run_ofctl(cmd, args):
    if cmd == "add-flows":
        bundles.append(args[0])
        return ""
    return next(dumps)


mock.patch.object(bridge.ovs_lib, "OVSBridge").start()
br = bridge.BGPChassisBridge(mock.Mock(hostdev_ips=[]), "br-fab1")
br.ovs_bridge.run_ofctl.side_effect = run_ofctl
mock.patch.object(br, "check_requirements_for_flows_met", return_value=True).start()
mock.patch.object(br, "compute_flows", return_value=flows).start()
for n in (1, 2, 3):
    reason = br.resync_flows()
    print("pass", n, reason or "unchanged", "bundles", len(bundles))

with mock.patch.object(bgp.loopingcall, "FixedIntervalLoopingCall") as looping:
    ext = bgp.BGPAgentExtension()
    ext.start()
    ext.start()
print("loops", looping.call_count, "interval",
      looping.return_value.start.call_args.kwargs["interval"])' 2>&1) || exit_code=$?
  assert_eq "the driven resync exits 0" "0" "$exit_code"
  assert_contains "the first pass writes the bundle" \
    "$(grep '^pass 1 ' <<< "$output")" "pass 1 no flows were applied yet bundles 1"
  assert_contains "a bridge that carries its flows gets no bundle" \
    "$(grep '^pass 2 ' <<< "$output")" "pass 2 unchanged bundles 1"
  assert_contains "a bridge that lost its flows gets the bundle again" \
    "$(grep '^pass 3 ' <<< "$output")" "pass 3 the bridge carries 1 flows, 2 expected bundles 2"
  assert_contains "the start hook starts one resync loop every 5 seconds" \
    "$(grep '^loops ' <<< "$output")" "loops 1 interval 5"
}

test_bgp_patch_complete_mapping_keys() {
  echo "Test: the agent start leaves complete BGP mapping keys alone"
  # patches/neutron/2026.2/0003-leave-complete-bgp-mapping-keys-of-another-writer-alone.patch.
  # The OVN operator writes ovn-bridge-mappings and
  # dynamic-routing-port-mapping, and without the patch the extension writes
  # both again at every agent start, in its own order and form. The start
  # event on a row that holds both keys complete, in the operator's form,
  # writes neither. On a row whose keys lack the peer bridges it writes both.
  if ! bgp_patches_expected; then
    echo "  SKIP: the ovn-bgp patches exist for neutron 29 (2026.2) only"
    return
  fi
  local output="" exit_code=0
  output=$(run_python_in_image \
    'from unittest import mock

from neutron.agent.ovn.extensions.bgp import events
from neutron.services.bgp import constants


def start(name, mappings, ports):
    ids = {constants.AGENT_BGP_PEER_BRIDGES: "br-fab1,br-fab2",
           "ovn-bridge-mappings": mappings}
    if ports:
        ids[constants.OVN_DYNAMIC_ROUTING_PORT_MAPPING] = ports
    agent_api = mock.MagicMock()
    with mock.patch.object(events.ovsdb, "set_ovn_bridge_mapping") as bridges:
        event = events.CreateLocalOVSEvent(agent_api)
        event.run(event.ROW_CREATE, mock.Mock(external_ids=ids), None)
    written = [",".join(c.args[1]) for c in bridges.call_args_list]
    written += [",".join(sorted(v.split(",")))
                for c in agent_api.ovs_idl.db_set.call_args_list
                for v in c.kwargs["external_ids"].values()]
    print(name, " ".join(written) or "-")


start("complete", "physnet1:br-ex,br-fab1:br-fab1,br-fab2:br-fab2",
      "br-fab1=br-fab1,br-fab2=br-fab2")
start("missing", "physnet1:br-ex", "")' 2>&1) || exit_code=$?
  assert_eq "the driven start event exits 0" "0" "$exit_code"
  assert_contains "complete keys of the operator get no write" \
    "$(grep '^complete ' <<< "$output")" "complete -"
  assert_contains "keys without the peer bridges get both writes" \
    "$(grep '^missing ' <<< "$output")" \
    "missing br-fab1:br-fab1,br-fab2:br-fab2,physnet1:br-ex br-fab1:br-fab1,br-fab2:br-fab2"
}

# --- Run all tests ---
echo "=== neutron container verification tests ==="
echo "Image: $IMAGE"
echo ""
test_neutron_db_manage_help
echo ""
test_neutron_status_help
echo ""
test_neutron_importable
echo ""
test_ovsdb_client_libraries_importable
echo ""
test_wsgi_module_resolvable
echo ""
test_api_paste_shipped
echo ""
test_companion_scripts_runnable
echo ""
test_ovsdb_client_binary
echo ""
test_metadata_agent_binaries
echo ""
test_runs_as_openstack_user
echo ""
test_no_build_tools_in_final_image
echo ""
test_uwsgi_runnable
echo ""
test_ovn_agent_binaries
echo ""
test_bgp_patch_vrf_host_flows
echo ""
test_bgp_patch_flow_resync
echo ""
test_bgp_patch_complete_mapping_keys
echo ""
echo "=== Results: $PASS passed, $FAIL failed ==="

if [ "$FAIL" -gt 0 ]; then
  exit 1
fi
