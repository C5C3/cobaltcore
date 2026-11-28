#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/nix-lock.sh refuses bad input before it writes anything, writes
# the release inputs into pyproject.toml and sources.json, writes the
# nova-compute group into the nova lock and refuses a release without its
# block, keeps the previous lock when a step fails, writes the noVNC hash and
# the four image pins and the operator vendor hashes,
# deletes the locks nothing pins, reports stale locks and pins, reports stale
# operator vendor hashes without running nix, resolves for
# the interpreter flake.nix builds the images with, and that the committed
# locks under nix/locks/ are the set the release files pin, the committed nova
# locks carry the nova-compute group, and the committed image pins and
# operator vendor hashes carry commits and hashes.
#
# The generator checks the release directory first and the tools of the mode
# next, so those failures need no tool at all. The other runs use a throwaway
# git repository with fixture release files for three services, the image
# pins, two fixture operators, a local OVN repository whose tree has an 'ovs'
# gitlink, and stub commands
# on PATH: nix answers each prefetch with a fixture upstream tree, fails each
# build with the vendor hash it "got" and logs its arguments, uv logs whether
# a uv.lock was there when it ran and writes a placeholder uv.lock. They need
# yq, jq, python3 and git and never reach the network. Every run uses the
# bash that runs this file. The generator needs Bash 4 or later past the
# tool check, so those runs skip under an older bash.
#
# Usage: bin/bats tests/unit/hack/nix_lock.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

GENERATOR="$PROJECT_ROOT/hack/nix-lock.sh"
LOCKS="$PROJECT_ROOT/nix/locks"
FIXTURE_REV=0123456789abcdef0123456789abcdef01234567
NOVNC_REV=63107bd06d9e1f6136ff21aeda8cd62cbf0d433e
OVS_REV=fedcba9876543210fedcba9876543210fedcba98
HVO_REV=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
KNA_REV=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
PROXY_REV=cccccccccccccccccccccccccccccccccccccccc
OVN_PIN=images/ovn/source.json
HVO_PIN=images/openstack-hypervisor-operator/source.json
KNA_PIN=images/kvm-node-agent/source.json
PROXY_PIN=images/keystone-federation-proxy/source.json

# recipe_hash <root> <path...> prints the sha256 the generator records as an
# operator's inputsHash: each path on a line of its own followed by the file,
# in the order given.
recipe_hash() {
  local root="$1" path sum
  shift
  sum=$(cd "$root" && for path in "$@"; do
    printf '%s\n' "$path"
    cat "$path"
  done | if command -v sha256sum >/dev/null 2>&1; then sha256sum; else shasum -a 256; fi)
  echo "${sum%% *}"
}

# operator_paths <root> <op> prints, sorted, the go.mod and go.sum of
# internal/common, of the operator and of every sibling its go.mod replaces,
# read with a sed backreference rather than the generator's parser.
operator_paths() {
  local root="$1" op="$2" sib
  {
    echo internal/common/go.mod
    echo internal/common/go.sum
    for sib in "$op" $(sed -n 's#^replace github\.com/c5c3/cobaltcore/operators/\([a-z0-9]*\) => \.\./\1$#\1#p' \
      "$root/operators/$op/go.mod"); do
      echo "operators/$sib/go.mod"
      echo "operators/$sib/go.sum"
    done
  } | LC_ALL=C sort
}

# operator_hash <root> <op> prints the inputsHash of that operator's files.
operator_hash() {
  # shellcheck disable=SC2046 # the paths carry no whitespace
  recipe_hash "$1" $(operator_paths "$1" "$2")
}

# can_run skips the test unless yq, jq, python3 and git are installed and the
# bash is 4 or later.
can_run() {
  require_tool yq jq python3 git
  if [ "${BASH_VERSINFO[0]}" -lt 4 ]; then
    skip "bash $BASH_VERSION has no associative arrays"
  fi
}

# make_tree sets tree to the path of a throwaway git repository with the
# generator, scripts/apply-constraint-overrides.sh, release files for the
# services placement (a setup.cfg naming openstack-placement, a
# .stestr.conf, a test-requirements.txt and a patch), horizon (no
# .stestr.conf) and barbican (no test-requirements.txt, a pyproject.toml
# naming openstack-barbican), the tempest pins, the noVNC pin, the four
# image pins, a local OVN repository in upstream/ovn whose tree has the 'ovs'
# gitlink $OVS_REV, and declares the stub nix and uv commands. The OVN pin names
# that repository's commit and has no ovs object yet; the hvo pin's hash is
# the one the stub prefetches, the kna pin's is not; the proxy pin has no
# hash yet. The operators alpha and beta have a go.mod and a go.sum each:
# alpha replaces internal/common, whose go.mod and go.sum are there too, and
# beta also replaces alpha. alpha's vendor.json carries the inputsHash of its
# files and the vendorHash sha256-kept; beta has none. The constraints spell
# PyMySQL as PyPI does, the base pin of nix/base-requirements.txt as pymysql.
# The stub uv logs to
# $STUB_DIR/state/uv.log; NIX_STUB_FAIL makes every nix call exit 9,
# NIX_STUB_FAIL_REF every nix call whose arguments contain its value,
# NIX_STUB_NO_GOT keeps a failing nix build from naming a hash.
# A test calls make_tree directly, because $( ) would lose the STUB_DIR that
# the stubs set. Each call first removes the stubs and logs of the last tree.
make_tree() {
  local ovn
  rm -rf "$BATS_TEST_TMPDIR/stubs"
  tree=$(mktemp -d "$BATS_TEST_TMPDIR/tree.XXXXXX")
  ovn="$tree/upstream/ovn"
  mkdir -p "$tree/hack" "$tree/scripts" "$tree/releases/2026.1" "$tree/overrides/2026.1" \
    "$tree/nix" "$tree/images/nova" "$tree/patches/placement/2026.1" \
    "$tree/images/ovn" "$tree/images/openstack-hypervisor-operator" "$tree/images/kvm-node-agent" \
    "$tree/images/keystone-federation-proxy" \
    "$tree/upstream/placement" "$tree/upstream/horizon" "$tree/upstream/barbican" "$ovn" \
    "$tree/internal/common" "$tree/operators/alpha" "$tree/operators/beta"
  cp "$GENERATOR" "$tree/hack/"
  cp "$PROJECT_ROOT/scripts/apply-constraint-overrides.sh" "$tree/scripts/"

  printf '%s\n' 'placement: "15.0.0"' 'horizon: "25.7.0"' 'barbican: "22.0.0"' \
    >"$tree/releases/2026.1/source-refs.yaml"
  printf '%s\n' 'tempest: "46.3.0"' 'barbican-tempest-plugin: "4.6.0"' \
    'keystone-tempest-plugin: "0.22.0"' 'neutron-tempest-plugin: "3.2.0"' \
    'cinder-tempest-plugin: "1.23.0"' >"$tree/releases/2026.1/test-refs.yaml"
  printf '%s\n' 'placement:' '  pip_extras: [ldap]' '  pip_packages: [lhafile]' \
    >"$tree/releases/2026.1/extra-packages.yaml"
  printf '%s\n' 'oslo.db===18.0.0' 'cryptography===43.0.3' 'horizon===25.7.0' 'PyMySQL===1.1.2' \
    >"$tree/releases/2026.1/upper-constraints.txt"
  echo '-horizon' >"$tree/overrides/2026.1/constraints.txt"
  printf '%s\n' 'cryptography==48.0.1' 'pymysql==1.2.3' 'uwsgi==2.0.31' \
    >"$tree/nix/base-requirements.txt"
  printf '{\n  "version": "v1.7.0",\n  "rev": "%s"\n}\n' "$NOVNC_REV" >"$tree/images/nova/novnc.json"

  git -C "$ovn" init --quiet
  git -C "$ovn" config uploadpack.allowFilter true
  git -C "$ovn" config uploadpack.allowAnySHA1InWant true
  echo ovn >"$ovn/README.rst"
  git -C "$ovn" add README.rst
  git -C "$ovn" update-index --add --cacheinfo "160000,$OVS_REV,ovs"
  git -C "$ovn" -c user.name=test -c user.email=test@localhost commit --quiet --message ovn
  jq -n --arg rev "$(git -C "$ovn" rev-parse HEAD)" '{version: "v26.03.2", rev: $rev, hash: "sha256-stale"}' \
    >"$tree/$OVN_PIN"
  jq -n --arg rev "$HVO_REV" '{rev: $rev, hash: "sha256-go", vendorHash: "sha256-kept"}' >"$tree/$HVO_PIN"
  jq -n --arg rev "$KNA_REV" '{rev: $rev, hash: "sha256-old", vendorHash: "sha256-old-vendor"}' \
    >"$tree/$KNA_PIN"
  jq -n --arg rev "$PROXY_REV" '{version: "v2.4.20.3", rev: $rev}' >"$tree/$PROXY_PIN"
  printf '%s\n' '--- a/placement/api.py' '+++ b/placement/api.py' \
    >"$tree/patches/placement/2026.1/0001-fix.patch"

  printf '%s\n' 'module github.com/c5c3/cobaltcore/internal/common' '' 'go 1.27.3' \
    >"$tree/internal/common/go.mod"
  echo 'example.com/common v1.0.0 h1:common=' >"$tree/internal/common/go.sum"
  printf '%s\n' 'module github.com/c5c3/cobaltcore/operators/alpha' '' 'go 1.27.3' '' \
    'replace github.com/c5c3/cobaltcore/internal/common => ../../internal/common' \
    >"$tree/operators/alpha/go.mod"
  echo 'example.com/alpha v1.0.0 h1:alpha=' >"$tree/operators/alpha/go.sum"
  printf '%s\n' 'module github.com/c5c3/cobaltcore/operators/beta' '' 'go 1.27.3' '' \
    'replace github.com/c5c3/cobaltcore/internal/common => ../../internal/common' '' \
    'replace github.com/c5c3/cobaltcore/operators/alpha => ../alpha' >"$tree/operators/beta/go.mod"
  echo 'example.com/beta v1.0.0 h1:beta=' >"$tree/operators/beta/go.sum"
  jq -n --arg inputsHash "$(operator_hash "$tree" alpha)" '{inputsHash: $inputsHash, vendorHash: "sha256-kept"}' \
    >"$tree/operators/alpha/vendor.json"

  printf '%s\n' '[metadata]' 'name = openstack-placement' >"$tree/upstream/placement/setup.cfg"
  printf '%s\n' '[DEFAULT]' 'test_path=./placement/tests' >"$tree/upstream/placement/.stestr.conf"
  printf '%s\n' '# Comment line' 'stestr>=1.0.0 # Apache-2.0' '' '-r requirements.txt' \
    '  oslotest>=3.2.0  ' >"$tree/upstream/placement/test-requirements.txt"
  printf '%s\n' '[project]' 'name = "horizon"' >"$tree/upstream/horizon/pyproject.toml"
  printf '%s\n' 'pytest>=5.3.5' >"$tree/upstream/horizon/test-requirements.txt"
  printf '%s\n' '[DEFAULT]' 'test_path=./barbican/tests' >"$tree/upstream/barbican/.stestr.conf"
  printf '%s\n' '[project]' 'name = "openstack-barbican"' >"$tree/upstream/barbican/pyproject.toml"

  stub_script nix <<EOF
[ -z "\${NIX_STUB_FAIL:-}" ] || exit 9
[ -z "\${NIX_STUB_FAIL_REF:-}" ] || case "\$*" in *"\$NIX_STUB_FAIL_REF"*) exit 9 ;; esac
case " \$* " in
  *" build "*)
    [ -n "\${NIX_STUB_NO_GOT:-}" ] || echo "         got:    sha256-vendor" >&2
    exit 1
    ;;
esac
for ref; do :; done
case "\$ref" in
  github:novnc/*) echo '{"locked":{"rev":"$NOVNC_REV"},"hash":"sha256-novnc","storePath":"/nonexistent"}' ;;
  github:ovn-org/*) echo '{"hash":"sha256-ovn","storePath":"/nonexistent"}' ;;
  github:openvswitch/*) echo '{"hash":"sha256-ovs","storePath":"/nonexistent"}' ;;
  github:cobaltcore-dev/*) echo '{"hash":"sha256-go","storePath":"/nonexistent"}' ;;
  github:OpenIDC/*) echo '{"hash":"sha256-openidc","storePath":"/nonexistent"}' ;;
  github:openstack/*)
    repo=\${ref#github:openstack/}
    echo "{\"locked\":{\"rev\":\"$FIXTURE_REV\"},\"hash\":\"sha256-fixture\",\"storePath\":\"$tree/upstream/\${repo%%/*}\"}"
    ;;
  *) exit 9 ;;
esac
EOF
  stub_script uv <<EOF
if [ -f uv.lock ]; then echo "seeded: \$(cat uv.lock)" >>"\$STUB_DIR/state/uv.log"; else echo unseeded >>"\$STUB_DIR/state/uv.log"; fi
[ -z "\${UV_STUB_FAIL:-}" ] || exit 4
echo "# stub lock" >uv.lock
EOF
  printf '%s\n' 'upstream/' >"$tree/.gitignore"
  git -C "$tree" init --quiet
  git -C "$tree" add --all
  git -C "$tree" -c user.name=test -c user.email=test@localhost commit --quiet --message fixture
}

# run_generator runs the generator of a tree with the stubs first on PATH and
# the tree's OVN repository as the remote of the gitlink fetch.
run_generator() {
  local tree="$1"
  shift
  with_stubs env NIX_LOCK_OVN_REMOTE="file://$tree/upstream/ovn" \
    "$BASH" "$tree/hack/nix-lock.sh" "$@"
}

# matches prints true when $1 matches the extended regular expression $2.
matches() {
  if [[ "$1" =~ $2 ]]; then echo true; else echo false; fi
}

# pin_state prints a checksum of the four image pins and the operator vendor
# hashes of a tree.
pin_state() {
  (cd "$1" && cat "$OVN_PIN" "$HVO_PIN" "$KNA_PIN" "$PROXY_PIN" operators/*/vendor.json) | cksum
}

# set_vendor_hash <tree> <op> <hash> rewrites the vendorHash of that
# operator's vendor.json and keeps its inputsHash.
set_vendor_hash() {
  jq --arg v "$3" '.vendorHash = $v' "$1/operators/$2/vendor.json" >"$1/pin.json"
  mv "$1/pin.json" "$1/operators/$2/vendor.json"
}

# builds_of <op> prints the logged nix builds of that operator.
builds_of() {
  stub_calls nix | grep ' build ' | grep -F "name = \"$1\";" || true
}

# lock_state prints a checksum of the names and contents of a lock directory.
lock_state() {
  (cd "$1" && ls -A && cat -- *) | cksum
}

# seed_lock writes a previous lock for placement into the tree.
seed_lock() {
  local dest="$1/nix/locks/2026.1/placement" file
  mkdir -p "$dest"
  for file in pyproject.toml uv.lock sources.json; do
    echo "previous $file" >"$dest/$file"
  done
}

# add_nova adds the service nova to a tree: its source-refs.yaml key, an
# upstream tree with a setup.cfg and a .stestr.conf, and the
# extra-packages.yaml blocks of nova and of nova-compute, the image the
# generator derives from nova. The nova-compute block names an extra, so its
# group starts with the project.
add_nova() {
  local tree="$1"
  echo 'nova: "33.0.0"' >>"$tree/releases/2026.1/source-refs.yaml"
  mkdir -p "$tree/upstream/nova"
  printf '%s\n' '[metadata]' 'name = nova' >"$tree/upstream/nova/setup.cfg"
  printf '%s\n' '[DEFAULT]' 'test_path=./nova/tests' >"$tree/upstream/nova/.stestr.conf"
  printf '%s\n' 'nova:' '  pip_extras: []' '  pip_packages: [pyroute2]' \
    'nova-compute:' '  pip_extras: [zvm]' '  pip_packages: [libvirt-python, pyroute2]' \
    >>"$tree/releases/2026.1/extra-packages.yaml"
}

# group_names <pyproject.toml> prints the names of the dependency groups in
# file order, on one line.
group_names() {
  sed -n '/^\[dependency-groups\]$/,/^\[tool/p' "$1" | sed -n 's/^\([a-z-]*\) = \[$/\1/p' |
    tr '\n' ' ' | sed 's/ $//'
}

# group_items <pyproject.toml> <group> prints the items of one dependency
# group, one per line, without quotes and commas.
group_items() {
  sed -n "/^$2 = \[\$/,/^\]\$/p" "$1" | sed -e '1d' -e '$d' -e 's/^ *"//' -e 's/",$//'
}

@test "a wrong argument list and an unknown release exit 1 before any tool runs" {
  local output exit_code=0

  output=$("$BASH" "$GENERATOR" keystone 2>&1) || exit_code=$?
  assert_eq "one service argument exits 1" "1" "$exit_code"
  assert_contains "the usage line is printed" "$output" "Usage:"

  exit_code=0
  output=$("$BASH" "$GENERATOR" --all extra 2>&1) || exit_code=$?
  assert_eq "--all with an argument exits 1" "1" "$exit_code"

  exit_code=0
  output=$(env PATH=/nonexistent "$BASH" "$GENERATOR" keystone 2027.9 2>&1) || exit_code=$?
  assert_eq "release 2027.9 exits 1" "1" "$exit_code"
  assert_eq "the message names the missing source-refs.yaml" \
    "nix-lock.sh: releases/2027.9/source-refs.yaml not found: is '2027.9' a release directory?" "$output"
}

@test "tools missing from PATH are named and the committed locks stay as they are" {
  local before after output exit_code=0

  before=$(cat "$LOCKS"/*/*/* | cksum)
  output=$(env PATH=/nonexistent "$BASH" "$GENERATOR" keystone 2026.1 2>&1) || exit_code=$?
  after=$(cat "$LOCKS"/*/*/* | cksum)

  assert_eq "an empty PATH exits 1" "1" "$exit_code"
  assert_eq "the message names all six tools" \
    "nix-lock.sh: required tool(s) not on PATH: uv nix yq jq python3 git" "$output"
  assert_eq "the committed lock files are unchanged" "$before" "$after"
}

@test "a name without a source-refs.yaml key and a missing tempest pin exit 1" {
  can_run

  local tree output exit_code=0
  make_tree
  output=$(run_generator "$tree" swift 2026.1 2>&1) || exit_code=$?
  assert_eq "swift exits 1" "1" "$exit_code"
  assert_contains "the message names the key and the file" \
    "$output" "nix-lock.sh: no key 'swift' in releases/2026.1/source-refs.yaml"
  assert_eq "nix was not called" "" "$(stub_calls nix)"

  sed -i.bak '/^cinder-tempest-plugin:/d' "$tree/releases/2026.1/test-refs.yaml"
  exit_code=0
  output=$(run_generator "$tree" tempest 2026.1 2>&1) || exit_code=$?
  assert_eq "tempest without the cinder plugin pin exits 1" "1" "$exit_code"
  assert_contains "the message names the plugin and test-refs.yaml" \
    "$output" "nix-lock.sh: no key 'cinder-tempest-plugin' in releases/2026.1/test-refs.yaml"
  assert_eq "no tempest lock was written" "false" \
    "$([ -e "$tree/nix/locks/2026.1/tempest" ] && echo true || echo false)"
}

@test "a service lock carries the project name, the release inputs and the seed" {
  can_run

  local tree out pyproject output exit_code=0
  make_tree
  out="$tree/nix/locks/2026.1/placement"
  pyproject="$out/pyproject.toml"
  seed_lock "$tree"

  output=$(run_generator "$tree" placement 2026.1 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"

  assert_file_matches "the header names the generator and make nix-lock" "$pyproject" \
    '^# Generated by hack/nix-lock.sh placement 2026.1; regenerate with make nix-lock, do not edit.$'
  assert_file_matches "the project name from setup.cfg carries the extras" \
    "$pyproject" '^    "openstack-placement\[ldap\]",$'
  assert_file_contains_fixed "the git source is keyed by the project name" "$pyproject" \
    "openstack-placement = { git = \"https://github.com/openstack/placement\", rev = \"$FIXTURE_REV\" }"
  assert_file_matches "the pip_packages are dependencies" "$pyproject" '^    "lhafile",$'
  assert_file_matches "a base package the constraints pin is listed by name" \
    "$pyproject" '^    "cryptography",$'
  assert_file_matches "a base pin matches its constraint case-insensitively" \
    "$pyproject" '^    "pymysql",$'
  assert_file_not_matches "the base version of a case-folded name is dropped" \
    "$pyproject" '"pymysql==1.2.3"'
  assert_file_matches "a base package the constraints lack keeps its pin" \
    "$pyproject" '^    "uwsgi==2.0.31",$'
  assert_file_matches "a === constraint is written with ==" "$pyproject" '^    "oslo.db==18.0.0",$'
  assert_file_not_matches "a constraint the overrides remove is left out" "$pyproject" '"horizon=='
  assert_file_matches "stestr keeps the range test-requirements.txt gives it" \
    "$pyproject" '^    "stestr>=1.0.0",$'
  assert_file_not_matches "stestr is not listed a second time" "$pyproject" '^    "stestr",$'
  assert_file_matches "testtools, which test-requirements.txt lacks, is added" \
    "$pyproject" '^    "testtools",$'
  assert_file_matches "surrounding whitespace is trimmed from a test requirement" \
    "$pyproject" '^    "oslotest>=3.2.0",$'
  assert_file_not_matches "a pip option is no test requirement" "$pyproject" '"-r requirements.txt"'
  assert_file_not_matches "a service no image derives from has no nova-compute group" \
    "$pyproject" '^nova-compute = \[$'
  assert_eq "sources.json carries the ref, commit, hash, project and patch" \
    "{\"ref\":\"15.0.0\",\"rev\":\"$FIXTURE_REV\",\"hash\":\"sha256-fixture\",\"project\":\"openstack-placement\",\"patches\":[\"patches/placement/2026.1/0001-fix.patch\"]}" \
    "$(jq -c . "$out/sources.json")"
  assert_eq "uv ran on the committed uv.lock" "seeded: previous uv.lock" "$(cat "$STUB_DIR/state/uv.log")"
  assert_eq "uv.lock is the file uv lock wrote" "# stub lock" "$(cat "$out/uv.lock")"
}

@test "a suite without .stestr.conf gets pytest, one without test-requirements.txt the stestr pair" {
  can_run

  local tree pyproject exit_code=0
  make_tree
  run_generator "$tree" horizon 2026.1 >/dev/null 2>&1 || exit_code=$?
  run_generator "$tree" barbican 2026.1 >/dev/null 2>&1 || exit_code=$?
  assert_eq "both runs exit 0" "0" "$exit_code"

  pyproject="$tree/nix/locks/2026.1/horizon/pyproject.toml"
  assert_file_matches "horizon gets the hacking pin of its tox py3 env" \
    "$pyproject" '^    "hacking>=7.0.0,<7.1.0",$'
  assert_file_matches "horizon keeps the pytest range of test-requirements.txt" \
    "$pyproject" '^    "pytest>=5.3.5",$'
  assert_file_not_matches "horizon gets no stestr" "$pyproject" '"stestr'

  pyproject="$tree/nix/locks/2026.1/barbican/pyproject.toml"
  assert_eq "barbican's test group is stestr and testtools alone" '"stestr", "testtools",' \
    "$(sed -n '/^test = \[$/,/^\]$/p' "$pyproject" | sed -e '1d' -e '$d' | tr -d '\n' | tr -s ' ' | sed 's/^ //')"
  assert_eq "a service without patches gets an empty list" "[]" \
    "$(jq -c .patches "$tree/nix/locks/2026.1/barbican/sources.json")"
  assert_eq "the pyproject.toml name is the project" "openstack-barbican" \
    "$(jq -r .project "$tree/nix/locks/2026.1/barbican/sources.json")"
  assert_file_contains_fixed "the git source is keyed by the pyproject.toml name" "$pyproject" \
    "openstack-barbican = { git = \"https://github.com/openstack/barbican\", rev = \"$FIXTURE_REV\" }"
  assert_eq "the uv stub ran unseeded for a new lock" "unseeded" "$(tail -n 1 "$STUB_DIR/state/uv.log")"
}

@test "the tempest lock pins the five test-refs.yaml keys and fetches nothing" {
  can_run

  local tree out pyproject output exit_code=0
  make_tree
  out="$tree/nix/locks/2026.1/tempest"
  pyproject="$out/pyproject.toml"

  output=$(run_generator "$tree" tempest 2026.1 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_file_matches "tempest is pinned" "$pyproject" '^    "tempest==46.3.0",$'
  assert_file_matches "the barbican plugin is pinned" "$pyproject" '^    "barbican-tempest-plugin==4.6.0",$'
  assert_file_matches "the cinder plugin is pinned" "$pyproject" '^    "cinder-tempest-plugin==1.23.0",$'
  assert_file_matches "the openstack CLI is a dependency" "$pyproject" '^    "python-openstackclient",$'
  assert_file_not_matches "tempest has no test group" "$pyproject" '^\[dependency-groups\]$'
  assert_file_not_matches "tempest has no git source" "$pyproject" '^\[tool.uv.sources\]$'
  assert_eq "sources.json holds the version and the project" '{"ref":"46.3.0","project":"tempest"}' \
    "$(jq -c . "$out/sources.json")"
  assert_eq "nix was not called" "" "$(stub_calls nix)"
}

@test "--all writes every lock and the noVNC hash and deletes the locks nothing pins" {
  can_run

  local tree output exit_code=0
  make_tree
  mkdir -p "$tree/nix/locks/2025.2/keystone" "$tree/nix/locks/2026.1/swift"
  touch "$tree/nix/locks/2025.2/keystone/uv.lock" "$tree/nix/locks/2026.1/swift/uv.lock"

  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_eq "one lock per source-refs key plus tempest" "barbican horizon placement tempest" \
    "$(cd "$tree/nix/locks/2026.1" && echo *)"
  assert_eq "a release nothing pins is deleted" "false" \
    "$([ -e "$tree/nix/locks/2025.2" ] && echo true || echo false)"
  assert_contains "the deletion of a name nothing pins is reported" "$output" \
    "nix-lock.sh: deleted nix/locks/2026.1/swift"
  assert_eq "novnc.json keeps version and rev and gains the hash, in that order" \
    "[\"version\",\"rev\",\"hash\"]" "$(jq -c 'keys_unsorted' "$tree/images/nova/novnc.json")"
  assert_eq "the hash is the prefetched one" "sha256-novnc" "$(jq -r .hash "$tree/images/nova/novnc.json")"
  assert_contains "the noVNC prefetch names the commit" "$(stub_calls nix)" \
    "github:novnc/noVNC/$NOVNC_REV"
}

@test "--check exits 0 on current locks and 1 with the stale message after a pin moved" {
  can_run

  local tree output exit_code=0
  make_tree
  run run_generator "$tree" --all
  git -C "$tree" add --all
  git -C "$tree" -c user.name=test -c user.email=test@localhost commit --quiet --message locks

  output=$(run_generator "$tree" --check 2>&1) || exit_code=$?
  assert_eq "a current tree exits 0" "0" "$exit_code"

  sed -i.bak 's/^placement: .*/placement: "15.0.1"/' "$tree/releases/2026.1/source-refs.yaml"
  rm -f "$tree/releases/2026.1/source-refs.yaml.bak"
  exit_code=0
  output=$(run_generator "$tree" --check 2>&1) || exit_code=$?
  assert_eq "a moved pin exits 1" "1" "$exit_code"
  assert_contains "the stale sources.json is listed" "$output" "nix/locks/2026.1/placement/sources.json"
  assert_contains "the stale message names make nix-lock" "$output" \
    "nix-lock.sh: the locks are stale; run make nix-lock and commit the result"
  assert_not_contains "an unchanged lock is not listed" "$output" " M nix/locks/2026.1/barbican"
}

@test "--all writes the OVN pin with the hash of each tree and the commit of the ovs gitlink" {
  can_run

  local tree output exit_code=0
  make_tree
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_eq "the pin holds version, rev, hash and ovs, in that order" '["version","rev","hash","ovs"]' \
    "$(jq -c keys_unsorted "$tree/$OVN_PIN")"
  assert_eq "ovs holds rev and hash, in that order" '["rev","hash"]' \
    "$(jq -c '.ovs | keys_unsorted' "$tree/$OVN_PIN")"
  assert_eq "ovs.rev is the commit of the gitlink" "$OVS_REV" "$(jq -r .ovs.rev "$tree/$OVN_PIN")"
  assert_eq "the hashes are the prefetched ones" "sha256-ovn sha256-ovs" \
    "$(jq -r '"\(.hash) \(.ovs.hash)"' "$tree/$OVN_PIN")"
  assert_contains "the OVS prefetch names the gitlink commit" "$(stub_calls nix)" \
    "github:openvswitch/ovs/$OVS_REV"
}

@test "a bad rev, an unfetchable commit and a tree without the ovs gitlink fail and leave the pins" {
  can_run

  local tree ovn before output exit_code=0
  make_tree
  ovn="$tree/upstream/ovn"
  git -C "$ovn" rm --cached --quiet ovs
  git -C "$ovn" -c user.name=test -c user.email=test@localhost commit --quiet --message "no gitlink"
  jq --arg rev "$(git -C "$ovn" rev-parse HEAD)" '.rev = $rev' "$tree/$OVN_PIN" >"$tree/pin.json"
  mv "$tree/pin.json" "$tree/$OVN_PIN"
  before=$(pin_state "$tree")

  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  assert_eq "a commit without the gitlink exits 1" "1" "$exit_code"
  assert_contains "the message names the commit" "$output" \
    "nix-lock.sh: ovn-org/ovn at $(git -C "$ovn" rev-parse HEAD) has no ovs gitlink"
  assert_eq "the pins are unchanged" "$before" "$(pin_state "$tree")"

  jq '.rev = "0000000000000000000000000000000000000000"' "$tree/$OVN_PIN" >"$tree/pin.json"
  mv "$tree/pin.json" "$tree/$OVN_PIN"
  before=$(pin_state "$tree")
  exit_code=0
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  assert_nonzero_exit "a commit the remote lacks fails" "$exit_code"
  assert_contains "the message names the commit" "$output" \
    "nix-lock.sh: cannot fetch ovn-org/ovn at 0000000000000000000000000000000000000000"
  assert_eq "the pins are unchanged after the failed fetch" "$before" "$(pin_state "$tree")"

  jq '.rev = "v26.03.2"' "$tree/$OVN_PIN" >"$tree/pin.json"
  mv "$tree/pin.json" "$tree/$OVN_PIN"
  exit_code=0
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  assert_eq "a tag as rev exits 1" "1" "$exit_code"
  assert_contains "the message names the pin" "$output" \
    "nix-lock.sh: images/ovn/source.json: rev is not a 40-character commit"
}

@test "a Go pin whose hash did not move keeps its vendorHash and builds nothing" {
  can_run

  local tree output exit_code=0
  make_tree
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_eq "the hvo pin is unchanged" \
    "{\"rev\":\"$HVO_REV\",\"hash\":\"sha256-go\",\"vendorHash\":\"sha256-kept\"}" \
    "$(jq -c . "$tree/$HVO_PIN")"
  assert_not_contains "no build ran for hvo" "$(stub_calls nix | grep ' build ')" \
    "images/openstack-hypervisor-operator/manager.nix"
}

@test "a Go pin whose hash moved gets the new hash and the vendor hash the build printed" {
  can_run

  local tree output exit_code=0
  make_tree
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_eq "the kna pin holds rev, the new hash and the printed vendor hash, in that order" \
    "{\"rev\":\"$KNA_REV\",\"hash\":\"sha256-go\",\"vendorHash\":\"sha256-vendor\"}" \
    "$(jq -c . "$tree/$KNA_PIN")"
  assert_contains "the build reads the goModules of the kna manager" \
    "$(stub_calls nix | grep ' build ')" "images/kvm-node-agent/manager.nix"
  assert_contains "the write is reported" "$output" "nix-lock.sh: wrote $KNA_PIN"
}

@test "a vendor-hash build that names no hash fails and leaves the pin" {
  can_run

  local tree before output exit_code=0
  make_tree
  before=$(cksum <"$tree/$KNA_PIN")
  output=$(NIX_STUB_NO_GOT=1 run_generator "$tree" --all 2>&1) || exit_code=$?
  assert_eq "the run exits 1" "1" "$exit_code"
  assert_contains "the message names the image" "$output" \
    "nix-lock.sh: kvm-node-agent: nix build printed no vendor hash"
  assert_eq "the kna pin is unchanged" "$before" "$(cksum <"$tree/$KNA_PIN")"
}

@test "--check reports a committed pin whose hash differs from the prefetched one" {
  can_run

  local tree output exit_code=0
  make_tree
  run run_generator "$tree" --all
  jq '.hash = "sha256-edited"' "$tree/$OVN_PIN" >"$tree/pin.json"
  mv "$tree/pin.json" "$tree/$OVN_PIN"
  git -C "$tree" add --all
  git -C "$tree" -c user.name=test -c user.email=test@localhost commit --quiet --message pins

  output=$(run_generator "$tree" --check 2>&1) || exit_code=$?
  assert_eq "an edited pin exits 1" "1" "$exit_code"
  assert_contains "the pin is listed" "$output" " M $OVN_PIN"
  assert_contains "the stale message names make nix-lock" "$output" \
    "nix-lock.sh: the locks are stale; run make nix-lock and commit the result"
}

@test "--all writes the hash of the mod_auth_openidc commit into the proxy pin" {
  can_run

  local tree output exit_code=0
  make_tree
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_eq "the pin holds version, rev and the added hash, in that order" '["version","rev","hash"]' \
    "$(jq -c keys_unsorted "$tree/$PROXY_PIN")"
  assert_eq "the hash is the prefetched one" "sha256-openidc" "$(jq -r .hash "$tree/$PROXY_PIN")"
  assert_eq "the version stays" "v2.4.20.3" "$(jq -r .version "$tree/$PROXY_PIN")"
  assert_contains "the prefetch names the commit" "$(stub_calls nix)" \
    "github:OpenIDC/mod_auth_openidc/$PROXY_REV"
}

@test "an empty and a malformed rev of the proxy and noVNC pins fail before the prefetch and leave the pin" {
  can_run

  local tree entry pin ref rev before output exit_code
  for entry in "$PROXY_PIN github:OpenIDC/" "images/nova/novnc.json github:novnc/"; do
    pin=${entry% *} ref=${entry#* }
    for rev in "" abc; do
      make_tree
      jq --arg rev "$rev" '.rev = $rev' "$tree/$pin" >"$tree/pin.json"
      mv "$tree/pin.json" "$tree/$pin"
      before=$(cksum <"$tree/$pin")
      exit_code=0
      output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
      soft assert_eq "$pin: rev '$rev' exits 1" "1" "$exit_code"
      soft assert_contains "$pin: rev '$rev' is named as no commit" "$output" \
        "nix-lock.sh: $pin: rev is not a 40-character commit"
      soft assert_not_contains "$pin: rev '$rev' prefetches nothing for the pin" "$(stub_calls nix)" \
        "$ref"
      soft assert_eq "$pin: rev '$rev' leaves the pin byte-identical" "$before" "$(cksum <"$tree/$pin")"
    done
  done
}

@test "a failing mod_auth_openidc prefetch exits with nix's status and leaves the proxy pin" {
  can_run

  local tree before exit_code=0
  make_tree
  before=$(cksum <"$tree/$PROXY_PIN")
  NIX_STUB_FAIL_REF=github:OpenIDC/ run_generator "$tree" --all >/dev/null 2>&1 || exit_code=$?
  assert_contains "the run reaches the mod_auth_openidc prefetch" "$(stub_calls nix)" \
    "github:OpenIDC/mod_auth_openidc/$PROXY_REV"
  assert_eq "a failing prefetch exits with nix's status" "9" "$exit_code"
  assert_eq "the proxy pin is byte-identical" "$before" "$(cksum <"$tree/$PROXY_PIN")"
}

@test "--check reports a committed proxy pin whose hash differs from the prefetched one" {
  can_run

  local tree output exit_code=0
  make_tree
  run run_generator "$tree" --all
  git -C "$tree" add --all
  git -C "$tree" -c user.name=test -c user.email=test@localhost commit --quiet --message pins
  jq '.hash = "sha256-edited"' "$tree/$PROXY_PIN" >"$tree/pin.json"
  mv "$tree/pin.json" "$tree/$PROXY_PIN"
  git -C "$tree" add --all
  git -C "$tree" -c user.name=test -c user.email=test@localhost commit --quiet --message "edited hash"

  output=$(run_generator "$tree" --check 2>&1) || exit_code=$?
  assert_eq "an edited proxy pin exits 1" "1" "$exit_code"
  assert_contains "the pin is listed" "$output" " M $PROXY_PIN"
}

@test "a Go pin with an unchanged hash and an empty vendorHash gets the vendor hash the build printed" {
  can_run

  local tree output exit_code=0
  make_tree
  jq '.vendorHash = ""' "$tree/$HVO_PIN" >"$tree/pin.json"
  mv "$tree/pin.json" "$tree/$HVO_PIN"
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_contains "the build reads the goModules of the hvo manager" \
    "$(stub_calls nix | grep ' build ')" "images/openstack-hypervisor-operator/manager.nix"
  assert_eq "the hvo pin holds the printed vendor hash" "sha256-vendor" \
    "$(jq -r .vendorHash "$tree/$HVO_PIN")"
}

@test "--check reports an ovs.rev that differs from the gitlink at the pinned OVN commit" {
  can_run

  local tree output exit_code=0
  make_tree
  run run_generator "$tree" --all
  jq '.ovs.rev = "1111111111111111111111111111111111111111"' "$tree/$OVN_PIN" >"$tree/pin.json"
  mv "$tree/pin.json" "$tree/$OVN_PIN"
  git -C "$tree" add --all
  git -C "$tree" -c user.name=test -c user.email=test@localhost commit --quiet --message pins

  output=$(run_generator "$tree" --check 2>&1) || exit_code=$?
  assert_eq "a foreign ovs.rev exits 1" "1" "$exit_code"
  assert_contains "the pin is listed" "$output" " M $OVN_PIN"
  assert_eq "ovs.rev is the commit of the gitlink again" "$OVS_REV" "$(jq -r .ovs.rev "$tree/$OVN_PIN")"
}

@test "a failing nix leaves the four image pins byte-identical" {
  can_run

  local tree before exit_code=0
  make_tree
  before=$(pin_state "$tree")
  NIX_STUB_FAIL=1 run_generator "$tree" --all >/dev/null 2>&1 || exit_code=$?
  assert_eq "a failing nix exits with its status" "9" "$exit_code"
  assert_eq "the four pins are unchanged" "$before" "$(pin_state "$tree")"
}

@test "an operator whose Go module files did not move keeps its vendorHash and builds nothing" {
  can_run

  local tree output exit_code=0
  make_tree
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_eq "alpha's pin is unchanged" \
    "{\"inputsHash\":\"$(operator_hash "$tree" alpha)\",\"vendorHash\":\"sha256-kept\"}" \
    "$(jq -c . "$tree/operators/alpha/vendor.json")"
  assert_eq "no build ran for alpha" "" "$(builds_of alpha)"
}

@test "an operator without vendor.json gets the inputsHash of its files and the vendor hash nix printed" {
  can_run

  local tree pin output exit_code=0
  make_tree
  pin="$tree/operators/beta/vendor.json"
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_eq "the pin holds inputsHash and vendorHash, in that order" '["inputsHash","vendorHash"]' \
    "$(jq -c keys_unsorted "$pin")"
  assert_eq "inputsHash covers beta's files, alpha's and internal/common's" \
    "$(recipe_hash "$tree" internal/common/go.mod internal/common/go.sum operators/alpha/go.mod \
      operators/alpha/go.sum operators/beta/go.mod operators/beta/go.sum)" "$(jq -r .inputsHash "$pin")"
  assert_eq "vendorHash is the one the build printed" "sha256-vendor" "$(jq -r .vendorHash "$pin")"
  assert_contains "the build reads the goModules of nix/lib/operator-image.nix for beta" \
    "$(builds_of beta)" "import ./nix/lib/operator-image.nix"
  assert_contains "the write is reported" "$output" "nix-lock.sh: wrote operators/beta/vendor.json"
}

@test "a moved go.sum recomputes the operator and every operator that replaces it, and no other" {
  can_run

  local tree op
  make_tree
  run run_generator "$tree" --all

  for op in alpha beta; do set_vendor_hash "$tree" "$op" sha256-kept; done
  stub_calls_clear
  echo 'example.com/alpha v1.1.0 h1:alpha2=' >>"$tree/operators/alpha/go.sum"
  run run_generator "$tree" --operators
  for op in alpha beta; do
    soft assert_eq "alpha's go.sum moves $op's inputsHash" "$(operator_hash "$tree" "$op")" \
      "$(jq -r .inputsHash "$tree/operators/$op/vendor.json")"
    soft assert_eq "alpha's go.sum recomputes $op's vendorHash" "sha256-vendor" \
      "$(jq -r .vendorHash "$tree/operators/$op/vendor.json")"
    soft assert_not_empty "alpha's go.sum builds $op" "$(builds_of "$op")"
  done

  for op in alpha beta; do set_vendor_hash "$tree" "$op" sha256-kept; done
  stub_calls_clear
  echo 'example.com/common v1.1.0 h1:common2=' >>"$tree/internal/common/go.sum"
  run run_generator "$tree" --all
  for op in alpha beta; do
    soft assert_eq "internal/common's go.sum recomputes $op's vendorHash" "sha256-vendor" \
      "$(jq -r .vendorHash "$tree/operators/$op/vendor.json")"
    soft assert_not_empty "internal/common's go.sum builds $op" "$(builds_of "$op")"
  done

  for op in alpha beta; do set_vendor_hash "$tree" "$op" sha256-kept; done
  stub_calls_clear
  echo 'example.com/beta v1.1.0 h1:beta2=' >>"$tree/operators/beta/go.sum"
  run run_generator "$tree" --operators
  assert_eq "beta's go.sum recomputes beta" "sha256-vendor" \
    "$(jq -r .vendorHash "$tree/operators/beta/vendor.json")"
  assert_eq "beta's go.sum leaves alpha, which does not replace beta" "sha256-kept" \
    "$(jq -r .vendorHash "$tree/operators/alpha/vendor.json")"
  assert_eq "beta's go.sum builds nothing for alpha" "" "$(builds_of alpha)"
}

@test "an operator pin with a current inputsHash and an empty vendorHash gets the vendor hash nix printed" {
  can_run

  local tree output exit_code=0
  make_tree
  set_vendor_hash "$tree" alpha ""
  output=$(run_generator "$tree" --all 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_not_empty "a build ran for alpha" "$(builds_of alpha)"
  assert_eq "alpha's pin holds the printed vendor hash" "sha256-vendor" \
    "$(jq -r .vendorHash "$tree/operators/alpha/vendor.json")"
}

@test "an operator vendor-hash build that names no hash fails and writes no pin" {
  can_run

  # --operators, since --all stops at the kna pin's build first.
  local tree before output exit_code=0
  make_tree
  before=$(cksum <"$tree/operators/alpha/vendor.json")
  output=$(NIX_STUB_NO_GOT=1 run_generator "$tree" --operators 2>&1) || exit_code=$?
  assert_eq "the run exits 1" "1" "$exit_code"
  assert_contains "the message names the operator" "$output" \
    "nix-lock.sh: beta: nix build printed no vendor hash"
  assert_eq "alpha's pin is byte-identical" "$before" "$(cksum <"$tree/operators/alpha/vendor.json")"
  assert_eq "no pin is written for beta" "false" \
    "$([ -e "$tree/operators/beta/vendor.json" ] && echo true || echo false)"
}

@test "an operator whose go.sum is missing fails before any nix call" {
  can_run

  # The operators run side by side, so beta, which replaces alpha, reports
  # the same file in a line of its own, in either order.
  local tree output exit_code=0
  make_tree
  rm "$tree/operators/alpha/go.sum"
  output=$(run_generator "$tree" --operators 2>&1) || exit_code=$?
  assert_eq "the run exits 1" "1" "$exit_code"
  assert_eq "the messages name each operator and the file" \
    $'nix-lock.sh: alpha: operators/alpha/go.sum not found\nnix-lock.sh: beta: operators/alpha/go.sum not found' \
    "$(LC_ALL=C sort <<<"$output")"
  assert_eq "nix was not called" "" "$(stub_calls nix)"
}

@test "--check-operators names a missing, a moved and an empty pin, writes nothing and runs no nix" {
  can_run

  local tree output exit_code=0
  make_tree
  output=$(run_generator "$tree" --check-operators 2>&1) || exit_code=$?
  assert_eq "a missing pin exits 1" "1" "$exit_code"
  assert_contains "the missing pin is listed" "$output" "operators/beta/vendor.json"
  assert_not_contains "a current pin is not listed" "$output" "operators/alpha/vendor.json"
  assert_contains "the stale message names make nix-lock" "$output" \
    "nix-lock.sh: the operator vendor hashes are stale; run make nix-lock and commit the result"
  assert_eq "nix was not called" "" "$(stub_calls nix)"
  assert_eq "nothing was written" "" "$(git -C "$tree" status --porcelain)"

  run run_generator "$tree" --operators
  stub_calls_clear
  exit_code=0
  output=$(run_generator "$tree" --check-operators 2>&1) || exit_code=$?
  assert_eq "current pins exit 0" "0" "$exit_code"
  assert_eq "the message says so" "nix-lock.sh: the operator vendor hashes are current" "$output"

  echo 'example.com/alpha v1.1.0 h1:alpha2=' >>"$tree/operators/alpha/go.sum"
  exit_code=0
  output=$(run_generator "$tree" --check-operators 2>&1) || exit_code=$?
  assert_eq "a moved go.sum exits 1" "1" "$exit_code"
  assert_contains "alpha's pin is listed" "$output" "operators/alpha/vendor.json"
  assert_contains "beta's pin, which covers alpha's go.sum, is listed" "$output" "operators/beta/vendor.json"

  git -C "$tree" checkout --quiet -- operators/alpha/go.sum
  set_vendor_hash "$tree" alpha ""
  exit_code=0
  output=$(run_generator "$tree" --check-operators 2>&1) || exit_code=$?
  assert_eq "an empty vendorHash exits 1" "1" "$exit_code"
  assert_contains "the pin with the empty vendorHash is listed" "$output" "operators/alpha/vendor.json"
  assert_eq "no --check-operators run called nix" "" "$(stub_calls nix)"
}

@test "--check lists an operator vendor.json that differs from the committed one" {
  can_run

  local tree output exit_code=0
  make_tree
  run run_generator "$tree" --all
  git -C "$tree" add --all
  git -C "$tree" -c user.name=test -c user.email=test@localhost commit --quiet --message pins
  set_vendor_hash "$tree" alpha sha256-kepT

  output=$(run_generator "$tree" --check 2>&1) || exit_code=$?
  assert_eq "an edited pin exits 1" "1" "$exit_code"
  assert_contains "the pin is listed" "$output" " M operators/alpha/vendor.json"
  assert_not_contains "an unedited pin is not listed" "$output" " M operators/beta/vendor.json"
}

@test "a refused patch, a failing prefetch and a failing uv lock leave the previous lock as it was" {
  can_run

  local tree dest before output exit_code=0
  make_tree
  dest="$tree/nix/locks/2026.1/placement"
  seed_lock "$tree"
  before=$(lock_state "$dest")

  printf '%s\n' '--- a/test-requirements.txt' '+++ b/test-requirements.txt' '@@ -1 +1,2 @@' \
    ' stestr>=1.0.0' '+fixtures>=3.0.0' >"$tree/patches/placement/2026.1/0002-test-requirements.patch"
  output=$(run_generator "$tree" placement 2026.1 2>&1) || exit_code=$?
  assert_eq "a requirement-editing patch exits 1" "1" "$exit_code"
  assert_contains "the message names the patch" "$output" \
    "patches/placement/2026.1/0002-test-requirements.patch edits the requirements"
  assert_eq "nix was not called" "" "$(stub_calls nix)"
  assert_eq "the lock is unchanged after the refusal" "$before" "$(lock_state "$dest")"

  rm "$tree/patches/placement/2026.1/0002-test-requirements.patch"
  exit_code=0
  NIX_STUB_FAIL=1 run_generator "$tree" placement 2026.1 >/dev/null 2>&1 || exit_code=$?
  assert_eq "a failing prefetch exits with nix's status" "9" "$exit_code"
  assert_eq "uv did not run after a failed prefetch" "" "$(cat "$STUB_DIR/state/uv.log" 2>/dev/null)"
  assert_eq "the lock is unchanged after a failed prefetch" "$before" "$(lock_state "$dest")"

  exit_code=0
  UV_STUB_FAIL=1 run_generator "$tree" placement 2026.1 >/dev/null 2>&1 || exit_code=$?
  assert_eq "a failing uv lock exits with uv's status" "4" "$exit_code"
  assert_eq "the lock is unchanged after a failed uv lock" "$before" "$(lock_state "$dest")"
}

@test "the nova lock carries the nova-compute block as a dependency group after the test group" {
  can_run

  local tree pyproject output exit_code=0
  make_tree
  add_nova "$tree"
  pyproject="$tree/nix/locks/2026.1/nova/pyproject.toml"

  output=$(run_generator "$tree" nova 2026.1 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "the run exits 0" "0" "$exit_code"
  assert_eq "the groups are test, then nova-compute" "test nova-compute" "$(group_names "$pyproject")"
  assert_eq "the group is the project with the block's extras, then its pip packages" \
    "nova[zvm] libvirt-python pyroute2" "$(group_items "$pyproject" nova-compute | tr '\n' ' ' | sed 's/ $//')"
  assert_file_matches "nova's own pip packages stay default dependencies" "$pyproject" '^    "pyroute2",$'
  assert_eq "libvirt-python is no default dependency" "" \
    "$(sed -n '/^dependencies = \[$/,/^\]$/p' "$pyproject" | grep libvirt-python)"

  sed -i.bak 's/^  pip_extras: \[zvm\]$/  pip_extras: []/' "$tree/releases/2026.1/extra-packages.yaml"
  exit_code=0
  run_generator "$tree" nova 2026.1 >/dev/null 2>&1 || exit_code=$?
  assert_eq "a block without extras exits 0" "0" "$exit_code"
  assert_eq "a block without extras lists its pip packages alone" "libvirt-python pyroute2" \
    "$(group_items "$pyproject" nova-compute | tr '\n' ' ' | sed 's/ $//')"
}

@test "a release without the nova-compute block fails before nix runs and keeps the nova lock" {
  can_run

  local tree dest before output exit_code=0 file
  make_tree
  add_nova "$tree"
  dest="$tree/nix/locks/2026.1/nova"
  mkdir -p "$dest"
  for file in pyproject.toml uv.lock sources.json; do
    echo "previous $file" >"$dest/$file"
  done
  before=$(lock_state "$dest")
  sed -i.bak '/^nova-compute:/,$d' "$tree/releases/2026.1/extra-packages.yaml"

  output=$(run_generator "$tree" nova 2026.1 2>&1) || exit_code=$?
  assert_eq "the run exits 1" "1" "$exit_code"
  assert_eq "the message names the block and the file" \
    "nix-lock.sh: no block 'nova-compute' in releases/2026.1/extra-packages.yaml" "$output"
  assert_eq "nix was not called" "" "$(stub_calls nix)"
  assert_eq "uv was not called" "" "$(cat "$STUB_DIR/state/uv.log" 2>/dev/null)"
  assert_eq "the nova lock is unchanged" "$before" "$(lock_state "$dest")"
}

@test "each committed nova lock carries the nova-compute group with libvirt-python after test" {
  local pyproject release found=0
  for pyproject in "$LOCKS"/*/nova/pyproject.toml; do
    [ -f "$pyproject" ] || continue
    found=$((found + 1))
    release=$(basename "$(dirname "$(dirname "$pyproject")")")
    soft assert_eq "$release: the groups are test, then nova-compute" "test nova-compute" \
      "$(group_names "$pyproject")"
    soft assert_contains "$release: the nova-compute group names libvirt-python" \
      "$(group_items "$pyproject" nova-compute)" "libvirt-python"
  done
  assert_eq "nix/locks holds a nova lock for each release" \
    "$(find "$PROJECT_ROOT/releases" -name source-refs.yaml | wc -l | tr -d ' ')" "$found"
}

@test "nix/locks holds one lock per source-refs key and release plus tempest" {
  require_tool yq jq

  local refs release want have name dir file
  for refs in "$PROJECT_ROOT"/releases/*/source-refs.yaml; do
    release=$(basename "$(dirname "$refs")")
    want=$( (yq -r 'keys | .[]' "$refs"; echo tempest) | sort | tr '\n' ' ')
    have=$(cd "$LOCKS/$release" 2>/dev/null && for dir in */; do echo "${dir%/}"; done | sort | tr '\n' ' ') || true
    soft assert_eq "nix/locks/$release holds the pinned names" "$want" "$have"
    for name in $want; do
      dir="$LOCKS/$release/$name"
      for file in pyproject.toml uv.lock sources.json; do
        [ -s "$dir/$file" ] || {
          soft fail "$dir/$file is missing or empty"
          continue
        }
      done
      soft assert_file_matches "$release/$name/pyproject.toml names the generator" "$dir/pyproject.toml" \
        "^# Generated by hack/nix-lock.sh $name $release; regenerate with make nix-lock, do not edit.$"
      if [ "$name" = tempest ]; then
        soft assert_eq "$release/tempest/sources.json holds ref and project" '["ref","project"]' \
          "$(jq -c keys_unsorted "$dir/sources.json")"
      else
        soft assert_eq "$release/$name/sources.json holds the five keys" '["ref","rev","hash","project","patches"]' \
          "$(jq -c keys_unsorted "$dir/sources.json")"
      fi
    done
  done
  assert_eq "placement's project is openstack-placement" "openstack-placement" \
    "$(jq -r .project "$LOCKS/2026.1/placement/sources.json")"
}

@test "the committed image pins and operator vendor hashes carry commits and hashes" {
  require_tool jq

  local commit='^[0-9a-f]{40}$' sri='^sha256-[A-Za-z0-9+/]{43}=$' pin value
  for value in "$(jq -r .rev "$PROJECT_ROOT/$OVN_PIN")" "$(jq -r .ovs.rev "$PROJECT_ROOT/$OVN_PIN")"; do
    soft assert_eq "$OVN_PIN carries the commit $value" true "$(matches "$value" "$commit")"
  done
  for value in "$(jq -r .hash "$PROJECT_ROOT/$OVN_PIN")" "$(jq -r .ovs.hash "$PROJECT_ROOT/$OVN_PIN")"; do
    soft assert_eq "$OVN_PIN carries the SRI hash $value" true "$(matches "$value" "$sri")"
  done
  assert_eq "$OVN_PIN names a vX.Y.Z tag" true \
    "$(matches "$(jq -r .version "$PROJECT_ROOT/$OVN_PIN")" '^v[0-9]+\.[0-9]+\.[0-9]+$')"
  for pin in "$HVO_PIN" "$KNA_PIN"; do
    soft assert_eq "$pin holds rev, hash and vendorHash, in that order" '["rev","hash","vendorHash"]' \
      "$(jq -c keys_unsorted "$PROJECT_ROOT/$pin")"
    soft assert_eq "$pin carries a commit" true "$(matches "$(jq -r .rev "$PROJECT_ROOT/$pin")" "$commit")"
    soft assert_eq "$pin carries an SRI hash" true "$(matches "$(jq -r .hash "$PROJECT_ROOT/$pin")" "$sri")"
    soft assert_eq "$pin carries an SRI vendor hash" true "$(matches "$(jq -r .vendorHash "$PROJECT_ROOT/$pin")" "$sri")"
  done
  assert_eq "$PROXY_PIN holds version, rev and hash, in that order" '["version","rev","hash"]' \
    "$(jq -c keys_unsorted "$PROJECT_ROOT/$PROXY_PIN")"
  assert_eq "$PROXY_PIN carries a commit" true "$(matches "$(jq -r .rev "$PROJECT_ROOT/$PROXY_PIN")" "$commit")"
  assert_eq "$PROXY_PIN carries an SRI hash" true "$(matches "$(jq -r .hash "$PROJECT_ROOT/$PROXY_PIN")" "$sri")"
  assert_eq "$PROXY_PIN names a vX.Y.Z or vX.Y.Z.W tag" true \
    "$(matches "$(jq -r .version "$PROJECT_ROOT/$PROXY_PIN")" '^v[0-9]+(\.[0-9]+){2,3}$')"
  local mod op
  for mod in "$PROJECT_ROOT"/operators/*/go.mod; do
    op=$(basename "$(dirname "$mod")")
    pin="operators/$op/vendor.json"
    soft assert_eq "$pin holds inputsHash and vendorHash, in that order" '["inputsHash","vendorHash"]' \
      "$(jq -c keys_unsorted "$PROJECT_ROOT/$pin" 2>/dev/null)"
    value=$(jq -r .inputsHash "$PROJECT_ROOT/$pin" 2>/dev/null) || true
    soft assert_eq "$pin carries a 64-hex inputsHash" true "$(matches "$value" '^[0-9a-f]{64}$')"
    soft assert_eq "$pin's inputsHash is the hash of the operator's Go module files" \
      "$(operator_hash "$PROJECT_ROOT" "$op")" "$value"
    soft assert_eq "$pin carries an SRI vendor hash" true \
      "$(matches "$(jq -r .vendorHash "$PROJECT_ROOT/$pin" 2>/dev/null)" "$sri")"
  done
}

@test "the locks resolve for the interpreter flake.nix builds the images with" {
  local flake_minor generator_minor pyproject
  flake_minor=$(sed -n 's/^ *pythonFor = pkgs: pkgs\.python3\([0-9][0-9]*\);$/3.\1/p' "$PROJECT_ROOT/flake.nix")
  generator_minor=$(sed -n 's/^PYTHON_MINOR=//p' "$GENERATOR")
  assert_not_empty "flake.nix names the interpreter of the images" "$flake_minor"
  assert_eq "PYTHON_MINOR is that interpreter" "$flake_minor" "$generator_minor"
  for pyproject in "$LOCKS"/*/*/pyproject.toml; do
    soft assert_file_contains_fixed "${pyproject#"$LOCKS"/} requires that interpreter" "$pyproject" \
      "requires-python = \"==${flake_minor}.*\""
  done
}

@test "nix-lock.sh is shellcheck-clean at --severity=warning" {
  require_tool shellcheck

  local output exit_code=0
  output=$(shellcheck --severity=warning "$GENERATOR" 2>&1) || exit_code=$?
  [ "$exit_code" -eq 0 ] || echo "$output"
  assert_eq "shellcheck exits 0" "0" "$exit_code"
}
