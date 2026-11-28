#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the two cluster modes of hack/dizzy.sh:
#   1. generate_clouds_yaml under EXTERNAL_CLUSTER=true writes the auth URL on
#      the Gateway's hostname, https://keystone.<suffix>/v3 for the suffix the
#      first DNS name of the Certificate openstack/openstack-gw-tls carries
#      after its `*.`, and logs it, without calling docker; a non-empty
#      DIZZY_AUTH_URL still wins, an empty one does not. It writes the ca.crt
#      of that Certificate's Secret, the lab CA, into lab-ca.pem beside
#      clouds.yaml and points cacert at that file instead of writing
#      verify: false; without the Certificate, with a DNS name that is no
#      wildcard, or without a CA in the Secret it exits 1 and writes no
#      clouds.yaml.
#   2. Without EXTERNAL_CLUSTER, and with EXTERNAL_CLUSTER=yes, it reads the
#      Keystone host port with `docker port <cluster>-control-plane 31443/tcp`
#      and falls back to :443, logging the fallback, when that fails. The
#      file keeps verify: false, and no Certificate is read.
#   3. A Secret that cannot be read, or one with an empty password, exits 1
#      with its error and writes no file; a single quote in the password is
#      doubled in the YAML scalar.
#   4. probe_ingest under EXTERNAL_CLUSTER=true calls no docker; when
#      localhost:8428 does not answer it returns 0 and prints the
#      VictoriaMetrics warning and the port-forward to open. In kind mode it
#      warns about a missing 30428 mapping and names no port-forward.
#   5. EXTERNAL_GATEWAY_CERTIFICATE names the namespace and name of
#      deploy/overlays/metal-stack/infrastructure/gateway-certificate.yaml, the
#      Certificate hack/deploy-infra.sh issues.
#   6. Run without a subcommand, the script prints a usage that names
#      EXTERNAL_CLUSTER and exits 1.
#   7. stage_dashboards exits 1 with the download error when the release
#      tarball cannot be fetched.
#   8. run_chaos under EXTERNAL_CLUSTER=true has dizzy verify Keystone against
#      lab-ca.pem even when the caller exports an OS_CACERT, which
#      gophercloud would prefer to the cacert of clouds.yaml.
#   9. run_pressure runs `dizzy keystone pressure` with the profile's file from
#      _output/dizzy/pressure/<label>/<profile>/, where dizzy writes its run
#      record; it exports with --otel only when the namespace dizzy exists, and
#      refuses a missing profile (listing the profiles), a malformed profile
#      name and a malformed label before it calls dizzy.
#  10. run_compare takes a run record or the newest run-*.json of a directory
#      for each side, hands DIZZY_ARGS to `dizzy keystone report --compare`
#      and keeps the comparison as text and HTML; a directory without a record
#      exits 1.
#
# The script is sourced in a subshell (its BASH_SOURCE guard keeps main() from
# running) with stub kubectl, docker and curl first on PATH. CLOUDS_FILE,
# REPO_ROOT, DIZZY_CACHE_DIR, PRESSURE_PROFILE_DIR and PRESSURE_OUTPUT_DIR are
# pointed at a temporary directory after sourcing, so a developer's
# _output/dizzy/ is never written.
#
# Usage: bin/bats tests/unit/hack/dizzy_sh.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

DIZZY_SH="$PROJECT_ROOT/hack/dizzy.sh"

LAB_AUTH_URL="https://keystone.154-41-192-90.nip.io/v3"
PORT_FORWARD_HINT="Open the port-forward first: kubectl -n dizzy port-forward svc/dizzy-victoria-metrics-server 8428:8428"

# What the reads of the Gateway's Certificate print by default: its first DNS
# name and its Secret (`get certificate openstack-gw-tls -n openstack -o
# jsonpath=...`), and that Secret, whose ca.crt is the lab CA and whose
# tls.crt, the Gateway's own certificate, stays out of the CA file.
LAB_CA_PEM="$(printf '%s\n' '-----BEGIN CERTIFICATE-----' 'bGFiLWNh' '-----END CERTIFICATE-----')"
LEAF_PEM="$(printf '%s\n' '-----BEGIN CERTIFICATE-----' 'Z2F0ZXdheQ==' '-----END CERTIFICATE-----')"
GATEWAY_CERT_FIELDS='*.154-41-192-90.nip.io openstack-gw-tls'

setup() {
  GATEWAY_SECRET_JSON="$(jq -cn --arg ca "$(printf '%s\n' "$LAB_CA_PEM" | base64 | tr -d '\n')" \
    --arg crt "$(printf '%s\n' "$LEAF_PEM" | base64 | tr -d '\n')" \
    '{metadata: {name: "openstack-gw-tls"}, data: {"ca.crt": $ca, "tls.crt": $crt}}')"
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# words_rule <words> [stub_on option...]
# A kubectl rule for the calls that hold the words at any place.
words_rule() {
  local words="$1" pattern
  shift
  for pattern in "$words" "$words *" "* $words" "* $words *"; do
    stub_on kubectl "$pattern" "$@"
  done
}

# make_stubs [env_var=value...]
# Declares the kubectl, docker and curl stubs. docker and curl answer from the
# environment. kubectl answers by rules for the KUBECTL_* and GATEWAY_*
# arguments of this call, and its rules of an earlier call are dropped:
#   KUBECTL_SECRET_RC  non-empty: `get secret` fails with NotFound
#   KUBECTL_PASSWORD   the password the Secret holds, which `get secret` prints
#                      base64-encoded (default s3cr3t; empty: prints nothing)
#   GATEWAY_CERT_FIELDS what `get certificate openstack-gw-tls ...` prints
#   GATEWAY_SECRET_JSON what `get secret openstack-gw-tls ...` prints
#   KUBECTL_NO_DIZZY_NS non-empty: `get namespace dizzy` fails with NotFound
#   DOCKER_PORT_OUT    what `docker port` prints (default nothing)
#   DOCKER_PORT_RC     exit code of `docker port` (default 0)
#   CURL_RC            exit code of curl (default 0)
make_stubs() {
  local assignment KUBECTL_SECRET_RC KUBECTL_PASSWORD=s3cr3t KUBECTL_NO_DIZZY_NS
  for assignment in "$@"; do
    case "$assignment" in KUBECTL_* | GATEWAY_*) local "${assignment?}" ;; esac
  done
  rm -rf "$BATS_TEST_TMPDIR/stubs/rules/kubectl"
  stub_on kubectl '*' --out-raw "$(printf '%s' "$KUBECTL_PASSWORD" | base64 | tr -d '\n')"
  words_rule "get secret openstack-gw-tls -n openstack" --out-raw "${GATEWAY_SECRET_JSON:-}"
  words_rule "get certificate openstack-gw-tls -n openstack" --out-raw "${GATEWAY_CERT_FIELDS:-}"
  if [ -n "${KUBECTL_SECRET_RC:-}" ]; then
    stub_on kubectl '*' --rc 1 \
      --err 'Error from server (NotFound): secrets "controlplane-keystone-admin-credentials" not found'
  fi
  if [ -n "${KUBECTL_NO_DIZZY_NS:-}" ]; then
    words_rule "get namespace dizzy" --rc 1 --err 'Error from server (NotFound): namespaces "dizzy" not found'
  else
    words_rule "get namespace dizzy"
  fi
  stub_script docker <<'STUB'
if [ -n "${DOCKER_PORT_OUT:-}" ]; then echo "$DOCKER_PORT_OUT"; fi
exit "${DOCKER_PORT_RC:-0}"
STUB
  stub_script curl <<'STUB'
exit "${CURL_RC:-0}"
STUB
}

# run_fn <tmp> <function> [env_var=value...]
# Sources hack/dizzy.sh with the stubs first on the real PATH and the given
# overrides, points CLOUDS_FILE at <tmp>/clouds.yaml and REPO_ROOT at
# <tmp>/repo, and runs <function>. Echoes combined output; returns its status.
# shellcheck disable=SC2034 # the functions of the sourced script read the three
run_fn() {
  local tmp="$1" fn="$2"
  shift 2
  make_stubs "$@"
  (
    unset EXTERNAL_CLUSTER KIND_CLUSTER DIZZY_SECRET DIZZY_CP_NAMESPACE DIZZY_AUTH_URL DIZZY_VERSION \
      DIZZY_SCENARIO DIZZY_ARGS DIZZY_PRESSURE_LABEL
    for assignment in "$@"; do
      case "$assignment" in KUBECTL_* | GATEWAY_*) ;; *) export "${assignment?}" ;; esac
    done
    PATH="$STUB_DIR/bin:$PATH"
    export PATH
    # shellcheck source=/dev/null
    source "$DIZZY_SH"
    CLOUDS_FILE="$tmp/clouds.yaml"
    REPO_ROOT="$tmp/repo"
    DIZZY_CACHE_DIR="$tmp/repo/_output/dizzy/${DIZZY_VERSION}"
    PRESSURE_PROFILE_DIR="$tmp/repo/tests/load/keystone-pressure"
    PRESSURE_OUTPUT_DIR="$tmp/repo/_output/dizzy/pressure"
    "$fn"
  ) 2>&1
}

# auth_url <file> — the auth_url line's value in a written clouds.yaml.
auth_url() {
  sed -n 's/^[[:space:]]*auth_url: //p' "$1"
}

# new_case <tmp> — empties the call log and removes a written clouds.yaml and
# CA file.
new_case() {
  stub_calls_clear
  rm -f "$1/clouds.yaml" "$1/lab-ca.pem"
}

# ---------------------------------------------------------------------------
# Test 1: the external auth URL
# ---------------------------------------------------------------------------
@test "generate_clouds_yaml under EXTERNAL_CLUSTER=true writes the URL on the Gateway's hostname without docker" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs

  new_case "$tmp"
  run run_fn "$tmp" generate_clouds_yaml EXTERNAL_CLUSTER=true "KUBECTL_PASSWORD=s3cr'et"
  assert_eq "it exits 0" "0" "$status"
  assert_eq "auth_url is on the Gateway's hostname" "$LAB_AUTH_URL" "$(auth_url "$tmp/clouds.yaml")"
  assert_contains "it logs the auth URL and where it comes from" "$output" \
    "Keystone auth URL: $LAB_AUTH_URL (EXTERNAL_CLUSTER=true, the Gateway's hostname)."
  assert_not_contains "docker is not called" "$(stub_calls)" "docker"
  assert_eq "the file is mode 600" "600" "$(stat -c '%a' "$tmp/clouds.yaml")"
  assert_file_contains_fixed "a single quote in the password is doubled" \
    "$tmp/clouds.yaml" "password: 's3cr''et'"
  assert_contains "kubectl reads the Gateway's Certificate" "$(stub_calls)" \
    "kubectl get certificate openstack-gw-tls -n openstack -o jsonpath={.spec.dnsNames[0]} {.spec.secretName}"
  assert_contains "and the Secret it names" "$(stub_calls)" \
    "kubectl get secret openstack-gw-tls -n openstack -o json"
  assert_eq "lab-ca.pem holds the lab CA alone" \
    "$LAB_CA_PEM" "$(cat "$tmp/lab-ca.pem")"
  assert_file_contains_fixed "cacert points at lab-ca.pem" \
    "$tmp/clouds.yaml" "    cacert: '$tmp/lab-ca.pem'"
  assert_file_not_matches "the file has no verify: false" "$tmp/clouds.yaml" "verify: false"

  new_case "$tmp"
  run run_fn "$tmp" generate_clouds_yaml EXTERNAL_CLUSTER=true DIZZY_AUTH_URL=https://example.test:9/v3
  assert_eq "with DIZZY_AUTH_URL it exits 0" "0" "$status"
  assert_eq "a non-empty DIZZY_AUTH_URL wins" "https://example.test:9/v3" "$(auth_url "$tmp/clouds.yaml")"
  assert_not_contains "and docker is not called" "$(stub_calls)" "docker"
  assert_file_contains_fixed "and cacert still points at lab-ca.pem" \
    "$tmp/clouds.yaml" "    cacert: '$tmp/lab-ca.pem'"

  new_case "$tmp"
  run run_fn "$tmp" generate_clouds_yaml EXTERNAL_CLUSTER=true DIZZY_AUTH_URL=
  assert_eq "with an empty DIZZY_AUTH_URL it exits 0" "0" "$status"
  assert_eq "an empty DIZZY_AUTH_URL gives the URL on the Gateway's hostname" "$LAB_AUTH_URL" \
    "$(auth_url "$tmp/clouds.yaml")"

  local fields
  for fields in '' 'keystone.154-41-192-90.nip.io openstack-gw-tls' '*.154-41-192-90.nip.io'; do
    new_case "$tmp"
    run run_fn "$tmp" generate_clouds_yaml EXTERNAL_CLUSTER=true "GATEWAY_CERT_FIELDS=$fields"
    soft assert_eq "without a wildcard and a Secret on the Certificate it exits 1 ('$fields')" "1" "$status"
    assert_contains "and names the Certificate" "$output" \
      "ERROR: found no Gateway certificate openstack/openstack-gw-tls with a DNS name"
    assert_eq "and writes no clouds.yaml" "false" "$([[ -e "$tmp/clouds.yaml" ]] && echo true || echo false)"
  done

  new_case "$tmp"
  run run_fn "$tmp" generate_clouds_yaml EXTERNAL_CLUSTER=true \
    'GATEWAY_SECRET_JSON={"metadata":{"name":"openstack-gw-tls"},"data":{"tls.crt":"Z2F0ZXdheQ=="}}'
  assert_eq "a Secret without ca.crt exits 1" "1" "$status"
  assert_contains "and says it sends no password unverified" "$output" \
    "dizzy sends the admin password only to a Keystone it can verify."
  assert_eq "and writes no clouds.yaml" "false" "$([[ -e "$tmp/clouds.yaml" ]] && echo true || echo false)"
}

# ---------------------------------------------------------------------------
# Test 2: the kind auth URL
# ---------------------------------------------------------------------------
@test "generate_clouds_yaml outside the external mode reads the Keystone host port with docker port" {
  local tmp mode
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs

  # Only the value true selects the external mode.
  for mode in "" EXTERNAL_CLUSTER=yes; do
    new_case "$tmp"
    run run_fn "$tmp" generate_clouds_yaml ${mode:+"$mode"} DOCKER_PORT_OUT=127.0.0.1:8443
    soft assert_eq "${mode:-no EXTERNAL_CLUSTER}: it exits 0" "0" "$status"
    soft assert_contains "${mode:-no EXTERNAL_CLUSTER}: docker port reads the kind node's 31443 mapping" \
      "$(stub_calls)" "docker port cobaltcore-control-plane 31443/tcp"
    soft assert_eq "${mode:-no EXTERNAL_CLUSTER}: auth_url takes the published host port" \
      "https://keystone.127-0-0-1.nip.io:8443/v3" "$(auth_url "$tmp/clouds.yaml")"
    soft assert_not_contains "${mode:-no EXTERNAL_CLUSTER}: no external auth URL line" "$output" "EXTERNAL_CLUSTER=true, the Gateway"
    soft assert_file_contains_fixed "${mode:-no EXTERNAL_CLUSTER}: the file keeps verify: false" \
      "$tmp/clouds.yaml" "    verify: false"
    soft assert_not_contains "${mode:-no EXTERNAL_CLUSTER}: no Certificate is read" "$(stub_calls)" "get certificate"

    new_case "$tmp"
    run run_fn "$tmp" generate_clouds_yaml ${mode:+"$mode"} DOCKER_PORT_RC=1
    soft assert_eq "${mode:-no EXTERNAL_CLUSTER}: a failing docker port exits 0" "0" "$status"
    soft assert_eq "${mode:-no EXTERNAL_CLUSTER}: auth_url falls back to :443" \
      "https://keystone.127-0-0-1.nip.io:443/v3" "$(auth_url "$tmp/clouds.yaml")"
    soft assert_contains "${mode:-no EXTERNAL_CLUSTER}: the fallback is logged" "$output" \
      "docker port probe for the Keystone host port failed; falling back to :443."
  done
}

# ---------------------------------------------------------------------------
# Test 3: the Secret
# ---------------------------------------------------------------------------
@test "generate_clouds_yaml exits 1 without a readable password and writes no file" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs

  new_case "$tmp"
  run run_fn "$tmp" generate_clouds_yaml EXTERNAL_CLUSTER=true KUBECTL_SECRET_RC=1
  assert_eq "a Secret that cannot be read exits 1" "1" "$status"
  assert_contains "and names the Secret and its namespace" "$output" \
    "ERROR: could not read admin Secret 'controlplane-keystone-admin-credentials' in namespace 'openstack'."
  assert_eq "no clouds.yaml is written" "false" "$([[ -e "$tmp/clouds.yaml" ]] && echo true || echo false)"

  new_case "$tmp"
  run run_fn "$tmp" generate_clouds_yaml EXTERNAL_CLUSTER=true KUBECTL_PASSWORD=
  assert_eq "a Secret with an empty password exits 1" "1" "$status"
  assert_contains "and says so" "$output" "has an empty password key"
  assert_eq "no clouds.yaml is written" "false" "$([[ -e "$tmp/clouds.yaml" ]] && echo true || echo false)"
}

# ---------------------------------------------------------------------------
# Test 4: the ingest probe
# ---------------------------------------------------------------------------
@test "probe_ingest asks docker only in kind mode and names the port-forward in external mode" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs

  new_case "$tmp"
  run run_fn "$tmp" probe_ingest EXTERNAL_CLUSTER=true
  assert_eq "external mode with VictoriaMetrics answering returns 0" "0" "$status"
  assert_eq "and prints nothing" "" "$output"
  assert_contains "curl probes localhost:8428/health" "$(stub_calls)" "curl -fsS http://localhost:8428/health"
  assert_not_contains "docker is not called" "$(stub_calls)" "docker"

  # curl's exit code for a refused connection.
  new_case "$tmp"
  run run_fn "$tmp" probe_ingest EXTERNAL_CLUSTER=true CURL_RC=7
  assert_eq "external mode without VictoriaMetrics still returns 0" "0" "$status"
  assert_contains "it warns that nothing answers" "$output" \
    "WARNING: no VictoriaMetrics at http://localhost:8428/health"
  assert_contains "and names the port-forward to open" "$output" "$PORT_FORWARD_HINT"
  assert_not_contains "it prints no 30428 warning" "$output" "30428 host-port mapping"
  assert_not_contains "docker is not called" "$(stub_calls)" "docker"

  new_case "$tmp"
  run run_fn "$tmp" probe_ingest CURL_RC=7
  assert_eq "kind mode without a mapping returns 0" "0" "$status"
  assert_contains "docker port reads the kind node's 30428 mapping" "$(stub_calls)" \
    "docker port cobaltcore-control-plane 30428/tcp"
  assert_contains "an empty answer gives the 30428 warning" "$output" \
    "WARNING: kind cluster 'cobaltcore' has no 30428 host-port mapping;"
  assert_not_contains "the kind mode names no port-forward" "$output" "Open the port-forward first"
}

# ---------------------------------------------------------------------------
# Test 5: the Certificate the two scripts share
# ---------------------------------------------------------------------------
@test "EXTERNAL_GATEWAY_CERTIFICATE names the Certificate hack/deploy-infra.sh issues" {
  local dizzy_cert template_cert
  # shellcheck source=/dev/null
  dizzy_cert="$(unset EXTERNAL_CLUSTER; source "$DIZZY_SH"; printf '%s' "$EXTERNAL_GATEWAY_CERTIFICATE")"
  template_cert="$(yq -N -r '.metadata.namespace + "/" + .metadata.name' \
    "$PROJECT_ROOT/deploy/overlays/metal-stack/infrastructure/gateway-certificate.yaml")"
  assert_not_empty "the template names its Certificate" "$template_cert"
  assert_eq "the two are equal" "$template_cert" "$dizzy_cert"
}

# ---------------------------------------------------------------------------
# Test 6: the usage
# ---------------------------------------------------------------------------
@test "hack/dizzy.sh without a subcommand prints a usage that names EXTERNAL_CLUSTER" {
  run bash "$DIZZY_SH"
  assert_eq "it exits 1" "1" "$status"
  assert_contains "it prints the usage" "$output" "Usage: hack/dizzy.sh <subcommand>"
  assert_contains "which names EXTERNAL_CLUSTER" "$output" "EXTERNAL_CLUSTER"
}

# ---------------------------------------------------------------------------
# Test 7: a failed download
# ---------------------------------------------------------------------------
@test "stage_dashboards exits 1 when the release tarball cannot be fetched" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs

  # curl's exit code for an HTTP error with -f.
  new_case "$tmp"
  run run_fn "$tmp" stage_dashboards DIZZY_VERSION=v0.0.0 CURL_RC=22
  assert_eq "a failed download exits 1" "1" "$status"
  assert_contains "and names the URL" "$output" \
    "ERROR: failed to download dizzy sources from https://github.com/B42Labs/dizzy/archive/refs/tags/v0.0.0.tar.gz"
  assert_eq "no dashboard is staged" "false" \
    "$([[ -e "$tmp/repo/deploy/bases/dizzy/dashboards" ]] && echo true || echo false)"
  assert_eq "no cache directory is left" "false" \
    "$([[ -e "$tmp/repo/_output/dizzy/v0.0.0" ]] && echo true || echo false)"
}

# ---------------------------------------------------------------------------
# Test 8: the CA file of the soak
# ---------------------------------------------------------------------------

# chaos_keystone — run_chaos for keystone; run_fn passes its function no args.
chaos_keystone() {
  run_chaos keystone
}

@test "run_chaos under EXTERNAL_CLUSTER=true has dizzy verify against lab-ca.pem despite an exported OS_CACERT" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs

  # go reports the pinned version, so ensure_binary installs nothing, and the
  # cache directory exists, so ensure_cache fetches nothing. dizzy picks its CA
  # file as gophercloud v2.12.0 does: a non-empty OS_CACERT first, the cacert of
  # the clouds.yaml in OS_CLIENT_CONFIG_FILE otherwise.
  stub_script go <<'STUB'
echo "dizzy ${DIZZY_VERSION}"
STUB
  mkdir -p "$tmp/repo/bin" "$tmp/repo/_output/dizzy/v0.0.0"
  cat >"$tmp/repo/bin/dizzy" <<'STUB'
#!/bin/bash
ca="${OS_CACERT:-$(sed -n "s/^ *cacert: '\(.*\)'\$/\1/p" "$OS_CLIENT_CONFIG_FILE")}"
echo "dizzy $* (CA file: $ca)" >>"$STUB_DIR/calls.log"
STUB
  chmod +x "$tmp/repo/bin/dizzy"

  # What Step 7 of docs/quick-start-metal-stack.md leaves exported, naming a
  # file the teardown deleted.
  new_case "$tmp"
  run run_fn "$tmp" chaos_keystone EXTERNAL_CLUSTER=true DIZZY_VERSION=v0.0.0 \
    OS_CACERT=/gone/lab-ca.pem
  assert_eq "it exits 0" "0" "$status"
  assert_contains "dizzy runs the keystone soak" "$(stub_calls)" \
    "dizzy keystone chaos --os-cloud devstack-c5c3"
  assert_contains "and verifies against lab-ca.pem, not OS_CACERT" "$(stub_calls)" \
    "(CA file: $tmp/lab-ca.pem)"
}

# ---------------------------------------------------------------------------
# Test 9: the pressure run
# ---------------------------------------------------------------------------

# make_dizzy_stubs <tmp> — a go that reports the pinned version, so
# ensure_binary installs nothing, and a bin/dizzy that logs its working
# directory and arguments to calls.log.
make_dizzy_stubs() {
  local tmp="$1"
  stub_script go <<'STUB'
echo "dizzy ${DIZZY_VERSION}"
STUB
  mkdir -p "$tmp/repo/bin"
  cat >"$tmp/repo/bin/dizzy" <<'STUB'
#!/bin/bash
echo "dizzy in $(pwd): $*" >>"$STUB_DIR/calls.log"
case " $* " in
  *" --format html "*) echo "<html>comparison</html>" ;;
  *" --compare "*) echo "Comparison table" ;;
esac
STUB
  chmod +x "$tmp/repo/bin/dizzy"
}

# The wrappers run_fn calls, since it passes its function no args.
pressure_warm_cache() { run_pressure warm-cache; }
pressure_missing() { run_pressure no-such-profile; }
pressure_bad_name() { run_pressure ../warm-cache; }
pressure_no_profile() { run_pressure; }

@test "run_pressure runs dizzy keystone pressure from the run record's directory" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs
  make_dizzy_stubs "$tmp"
  mkdir -p "$tmp/repo/tests/load/keystone-pressure"
  : >"$tmp/repo/tests/load/keystone-pressure/warm-cache.yaml"
  : >"$tmp/repo/tests/load/keystone-pressure/revocation-lookup.yaml"

  new_case "$tmp"
  run run_fn "$tmp" pressure_warm_cache DIZZY_VERSION=v0.0.0 DIZZY_PRESSURE_LABEL=base \
    "DIZZY_ARGS=--duration 2m --seed 7"
  assert_eq "it exits 0" "0" "$status"
  assert_contains "dizzy runs the profile's file from the label's run directory" "$(stub_calls)" \
    "dizzy in $tmp/repo/_output/dizzy/pressure/base/warm-cache: keystone pressure --os-cloud devstack-c5c3 --scenario $tmp/repo/tests/load/keystone-pressure/warm-cache.yaml --otel --duration 2m --seed 7"
  assert_file_contains_fixed "with the generated clouds.yaml" "$tmp/clouds.yaml" "devstack-c5c3:"

  new_case "$tmp"
  run run_fn "$tmp" pressure_warm_cache DIZZY_VERSION=v0.0.0 KUBECTL_NO_DIZZY_NS=1
  assert_eq "without the dizzy stack it exits 0" "0" "$status"
  assert_contains "and says it exports nothing" "$output" \
    "No dizzy stack (namespace dizzy); the run exports no metrics."
  assert_contains "the default label is run" "$(stub_calls)" \
    "dizzy in $tmp/repo/_output/dizzy/pressure/run/warm-cache: keystone pressure"
  assert_not_contains "and dizzy runs without --otel" "$(stub_calls)" "--otel"

  new_case "$tmp"
  run run_fn "$tmp" pressure_missing DIZZY_VERSION=v0.0.0
  assert_eq "a missing profile exits 1" "1" "$status"
  assert_contains "and names the file it looked for" "$output" \
    "ERROR: no pressure scenario at $tmp/repo/tests/load/keystone-pressure/no-such-profile.yaml; the profiles are:"
  assert_contains "and lists the profiles" "$output" "revocation-lookup"
  assert_not_contains "dizzy is not called" "$(stub_calls)" "dizzy in"

  new_case "$tmp"
  run run_fn "$tmp" pressure_bad_name DIZZY_VERSION=v0.0.0
  assert_eq "a malformed profile name exits 1" "1" "$status"
  assert_contains "and says what a name looks like" "$output" "must be a name such as warm-cache"

  new_case "$tmp"
  run run_fn "$tmp" pressure_warm_cache DIZZY_VERSION=v0.0.0 DIZZY_PRESSURE_LABEL=../x
  assert_eq "a malformed label exits 1" "1" "$status"
  assert_contains "and names the variable" "$output" "DIZZY_PRESSURE_LABEL '../x' must start with"
  assert_not_contains "dizzy is not called" "$(stub_calls)" "dizzy in"

  new_case "$tmp"
  run run_fn "$tmp" pressure_no_profile DIZZY_VERSION=v0.0.0
  assert_eq "no profile exits 1" "1" "$status"
  assert_contains "with the usage" "$output" "Usage: hack/dizzy.sh <subcommand>"
}

# ---------------------------------------------------------------------------
# Test 10: the comparison
# ---------------------------------------------------------------------------

compare_dirs() { run_compare "$COMPARE_BASE" "$COMPARE_OTHER"; }

@test "run_compare compares the newest records of two directories, or two files" {
  local tmp
  tmp="$(mktemp -d "$BATS_TEST_TMPDIR/case.XXXXXX")"
  make_stubs
  make_dizzy_stubs "$tmp"

  mkdir -p "$tmp/base" "$tmp/patched" "$tmp/empty"
  : >"$tmp/base/run-old.json"
  : >"$tmp/base/run-new.json"
  touch -t 202601010000 "$tmp/base/run-old.json"
  touch -t 202602010000 "$tmp/base/run-new.json"
  : >"$tmp/patched/run-p.json"

  new_case "$tmp"
  run run_fn "$tmp" compare_dirs DIZZY_VERSION=v0.0.0 "COMPARE_BASE=$tmp/base" \
    "COMPARE_OTHER=$tmp/patched" DIZZY_ARGS=--allow-mismatch
  assert_eq "it exits 0" "0" "$status"
  assert_contains "the newest record of each directory is compared" "$(stub_calls)" \
    "keystone report --run $tmp/base/run-new.json --compare $tmp/patched/run-p.json --allow-mismatch"
  assert_contains "the table goes to stdout" "$output" "Comparison table"
  assert_file_contains_fixed "and is kept as text" \
    "$tmp/repo/_output/dizzy/pressure/compare/run-new-vs-run-p.txt" "Comparison table"
  assert_file_contains_fixed "and as HTML" \
    "$tmp/repo/_output/dizzy/pressure/compare/run-new-vs-run-p.html" "<html>comparison</html>"

  new_case "$tmp"
  run run_fn "$tmp" compare_dirs DIZZY_VERSION=v0.0.0 "COMPARE_BASE=$tmp/base/run-old.json" \
    "COMPARE_OTHER=$tmp/patched/run-p.json"
  assert_eq "two files exit 0" "0" "$status"
  assert_contains "and are compared as given" "$(stub_calls)" \
    "keystone report --run $tmp/base/run-old.json --compare $tmp/patched/run-p.json"

  new_case "$tmp"
  run run_fn "$tmp" compare_dirs DIZZY_VERSION=v0.0.0 "COMPARE_BASE=$tmp/empty" \
    "COMPARE_OTHER=$tmp/patched"
  assert_eq "a directory without a record exits 1" "1" "$status"
  assert_contains "and says so" "$output" "ERROR: no run-*.json in $tmp/empty."
  assert_not_contains "dizzy is not called" "$(stub_calls)" "dizzy in"
}
