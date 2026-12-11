#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-kolla-probe.sh, the three probes of the brownfield Kolla
# leg (#1951):
#   - a missing or unknown probe, or a second argument, exits 2, a missing
#     target.env exits 1 and names the file;
#   - reach writes six rows plus the ClusterIP row, keeps writing after a
#     refused connection, and fails on any failed row but the ClusterIP one;
#   - rabbitmq says rabbitmq_left_out=yes only when every condition holds,
#     and no when any one of them does not;
#   - korc writes six rows behind the K-ORC commit, matches what K-ORC's
#     source says, and fails on a row that differs, a CR that times out, a
#     lookup that fails or a Region import that is not Available, which
#     applies no Endpoint CR and waits for none;
#   - the admin password is on no command line, and its Secret files are
#     mode 600.
#
# No test reaches a cluster, a Docker daemon or a network: kubectl and docker
# are fakes whose rules answer each check of the probe program with the line
# the program would print, and K-ORC's CRs exist only as the YAML the fake of
# kubectl apply collects in $STUB_DIR/state/applied. The program itself runs
# without a network for a bad call, and against servers on 127.0.0.1 for
# each of its checks.
#
# Usage: bin/bats tests/unit/hack/ci_kolla_probe.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

PROBE_SH="$PROJECT_ROOT/hack/ci-kolla-probe.sh"
PASSWORD="Zq8sPw0rdFromGenpwd"
TAB="$(printf '\t')"
POD_EXEC='exec -i -n kolla-probe kolla-probe -- python3 -'
TOOLBOX='*exec -i -e KOLLA_ADMIN_PASSWORD kolla_toolbox python3 -'

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# kubectl_rules
# kubectl as the probe sees it on a kind cluster with K-ORC behaving as its
# source says: an adopted row of a managed CR goes with the CR, a detached or
# imported one stays. Service ids are svc-<case>, endpoint ids ep-<case>.
kubectl_rules() {
  stub_on kubectl '*'
  stub_on kubectl 'apply -f -' --exec 'cat >>"$STUB_DIR/state/applied"'
  stub_on kubectl 'get svc kolla-http -n kolla-probe -o jsonpath={.spec.ports\[0\].nodePort}' --out 31234
  stub_on kubectl 'get svc kolla-http -n kolla-probe -o jsonpath={.spec.clusterIP}' --out 10.96.12.34
  stub_on kubectl "$POD_EXEC http-get *" --out "ok${TAB}HTTP 200"
  stub_on kubectl "$POD_EXEC token *" --out "ok${TAB}HTTP 201"
  stub_on kubectl "$POD_EXEC greeting 198.18.0.250 3306" --out "ok${TAB}server 8.0.11"
  stub_on kubectl "$POD_EXEC greeting 198.18.0.10 3306" --out "ok${TAB}server 5.5.5-10.11.10-MariaDB"
  stub_on kubectl "$POD_EXEC memcached *" --out "ok${TAB}VERSION 1.6.24"
  # Arguments: exec -i -n kolla-probe kolla-probe -- python3 - <mode> <auth url> …
  stub_on kubectl "$POD_EXEC service-create *" --exec 'printf "ok\tsvc-%s\n" "${11}"'
  stub_on kubectl "$POD_EXEC endpoint-create *" --exec 'printf "ok\tep-%s\n" "${12##*/}"'
  stub_on kubectl "$POD_EXEC exists *" --exec '
case "${12}" in
  *-managed-delete) printf "ok\tabsent\n" ;;
  *) printf "ok\tpresent\n" ;;
esac'
  # Arguments: get -n kolla-probe <plural>.openstack.k-orc.cloud/<name> -o …
  stub_on kubectl 'get -n kolla-probe *.openstack.k-orc.cloud/* -o jsonpath={.status.id}' --exec '
name="${4##*/}"
case "$name" in
  kolla-itp-*) c=import-then-promote ;;
  *) c="${name#kolla-}" ;;
esac
case "$4" in
  services.*) printf "svc-%s" "$c" ;;
  endpoints.*) printf "ep-%s" "$c" ;;
esac'
}

# docker_rules <node address>
# docker of the runner and, behind exec, of the target: the kind node, the
# toolbox checks, and a Keystone that runs without RabbitMQ.
docker_rules() {
  stub_on docker '*'
  stub_on docker 'inspect --format * cobaltcore-control-plane' --out "$1"
  stub_on docker "$TOOLBOX http-get http://$1:31234/" --out "ok${TAB}HTTP 200"
  stub_on docker "$TOOLBOX http-get http://10.96.12.34:8080/" \
    --out "fail${TAB}TimeoutError: timed out" --rc 1
  stub_on docker "$TOOLBOX token *" --out "ok${TAB}HTTP 201"
  stub_on docker '*ps -a --format {{.Names}}' --out 'keystone
keystone_fernet
keystone_ssh
mariadb
memcached
kolla_toolbox'
  stub_on docker '*exec keystone cat /etc/keystone/keystone.conf' --out '[DEFAULT]
debug = False

[oslo_messaging_notifications]
transport_url = rabbit://
driver = noop

[cache]
backend = oslo_cache.memcache_pool'
  stub_on docker '*inspect --format * keystone' --out healthy
  stub_on docker '*exec keystone sh -c *' --out '2026-12-10 10:00:01.123 22 INFO keystone.server.flask.core [-] Starting
2026-12-10 10:00:02.456 22 WARNING oslo_config.cfg [-] Deprecated option'
}

setup() {
  export KOLLA_WORK="$BATS_TEST_TMPDIR/work"
  export KOLLA_OUT="$BATS_TEST_TMPDIR/out"
  export KIND_CLUSTER=cobaltcore
  unset KORC_SOURCE WAIT_TIMEOUT
  mkdir -p "$KOLLA_WORK"
  target_env 198.18.0.10 198.18.0.250
  local cmd
  for cmd in python3 curl sudo ip; do
    stub_on "$cmd" '*' --rc 97 --err "tripwire: $cmd"
  done
  kubectl_rules
  docker_rules 198.18.0.3
}

# target_env <API address> <VIP> — The target.env hack/ci-kolla-deploy.sh writes.
target_env() {
  printf 'KOLLA_API_ADDRESS=%s\nKOLLA_VIP=%s\nKOLLA_ADMIN_PASSWORD=%s\n' "$1" "$2" "$PASSWORD" \
    >"$KOLLA_WORK/target.env"
}

# run_probe <probe> — Run the script under test with the fakes first on PATH.
run_probe() {
  run with_stubs bash "$PROBE_SH" "$@"
}

# korc_rows — The rows of korc.tsv without its comment line.
korc_rows() {
  grep -v '^#' "$KOLLA_OUT/korc.tsv"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "a missing or unknown probe, or a second argument, exits 2" {
  run_probe
  assert_eq "no probe exits 2" "2" "$status"
  assert_contains "with an annotation" "$output" "::error::hack/ci-kolla-probe.sh: no probe named"
  run_probe ping
  assert_eq "an unknown probe exits 2" "2" "$status"
  assert_contains "with an annotation" "$output" "::error::hack/ci-kolla-probe.sh: unknown probe 'ping'"
  run_probe reach korc
  assert_eq "a second argument exits 2" "2" "$status"
  assert_contains "with an annotation" "$output" "::error::hack/ci-kolla-probe.sh: one argument only"
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "every probe without target.env exits 1 and names the file" {
  local probe
  rm "$KOLLA_WORK/target.env"
  for probe in reach rabbitmq korc; do
    run_probe "$probe"
    assert_eq "$probe exits 1" "1" "$status"
    assert_contains "$probe names the file" "$output" \
      "::error::hack/ci-kolla-probe.sh: $KOLLA_WORK/target.env is missing"
  done
  assert_eq "nothing is called" "" "$(stub_calls)"
}

@test "a target.env without a password exits 1" {
  printf 'KOLLA_API_ADDRESS=198.18.0.10\nKOLLA_VIP=198.18.0.250\n' >"$KOLLA_WORK/target.env"
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_contains "the annotation names what is missing" "$output" "lacks KOLLA_API_ADDRESS, KOLLA_VIP or KOLLA_ADMIN_PASSWORD"
}

@test "reach with every connection answering writes six ok rows and the ClusterIP row" {
  run_probe reach
  assert_eq "exits 0" "0" "$status"
  assert_eq "the seven rows" "pod${TAB}keystone-version${TAB}http://198.18.0.250:5000/v3${TAB}ok${TAB}HTTP 200
pod${TAB}keystone-token${TAB}http://198.18.0.250:5000/v3/auth/tokens${TAB}ok${TAB}HTTP 201
pod${TAB}proxysql${TAB}198.18.0.250:3306${TAB}ok${TAB}server 8.0.11
pod${TAB}mariadb${TAB}198.18.0.10:3306${TAB}ok${TAB}server 5.5.5-10.11.10-MariaDB
pod${TAB}memcached${TAB}198.18.0.10:11211${TAB}ok${TAB}VERSION 1.6.24
target${TAB}nodeport${TAB}http://198.18.0.3:31234/${TAB}ok${TAB}HTTP 200
target${TAB}clusterip${TAB}http://10.96.12.34:8080/${TAB}fail${TAB}TimeoutError: timed out" \
    "$(cat "$KOLLA_OUT/reach.tsv")"
  assert_contains "the node address is read on brownfield-kolla" "$(stub_calls docker)" \
    'inspect --format {{with index .NetworkSettings.Networks "brownfield-kolla"}}{{.IPAddress}}{{end}} cobaltcore-control-plane'
  assert_contains "the toolbox is reached through the container" "$(stub_calls docker)" \
    "exec -i -e KOLLA_ADMIN_PASSWORD brownfield-kolla-host docker exec -i -e KOLLA_ADMIN_PASSWORD kolla_toolbox python3 - http-get http://198.18.0.3:31234/"
}

@test "reach with MariaDB refusing fails that row, writes the others and exits 1" {
  stub_on kubectl "$POD_EXEC greeting 198.18.0.10 3306" \
    --out "fail${TAB}ConnectionRefusedError: [Errno 111] Connection refused" --rc 1
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_eq "the MariaDB row fails with the exception" \
    "pod${TAB}mariadb${TAB}198.18.0.10:3306${TAB}fail${TAB}ConnectionRefusedError: [Errno 111] Connection refused" \
    "$(grep "${TAB}mariadb${TAB}" "$KOLLA_OUT/reach.tsv")"
  assert_eq "all seven rows are written" "7" "$(grep -c . "$KOLLA_OUT/reach.tsv")"
  assert_contains "an annotation says so" "$output" "::error::hack/ci-kolla-probe.sh: a reachability check failed"
}

@test "reach with only the ClusterIP GET failing exits 0" {
  run_probe reach
  assert_eq "exits 0" "0" "$status"
  assert_eq "the ClusterIP row is the only failed one" "clusterip" \
    "$(awk -F '\t' '$4 != "ok" { print $2 }' "$KOLLA_OUT/reach.tsv")"
}

@test "a check whose kubectl exec fails is a failed row with kubectl's message" {
  stub_on kubectl "$POD_EXEC memcached *" --rc 1 \
    --err 'error: unable to upgrade connection: container not found ("probe")'
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_eq "the row carries the message" \
    "pod${TAB}memcached${TAB}198.18.0.10:11211${TAB}fail${TAB}error: unable to upgrade connection: container not found (\"probe\")" \
    "$(grep "${TAB}memcached${TAB}" "$KOLLA_OUT/reach.tsv")"
}

@test "reach creates locked-down probe pods and a NodePort Service" {
  run_probe reach
  assert_eq "exits 0" "0" "$status"
  local applied
  applied="$(cat "$STUB_DIR/state/applied")"
  assert_contains "the probe pod runs the keystone image" "$applied" "image: ghcr.io/c5c3/keystone:2026.1"
  assert_contains "as the keystone user" "$applied" "runAsUser: 42424"
  assert_contains "without privilege escalation" "$applied" "allowPrivilegeEscalation: false"
  assert_contains "the password comes from the Secret" "$applied" "name: kolla-probe-admin"
  assert_contains "the Service is a NodePort" "$applied" "type: NodePort"
  assert_contains "whose pod serves an empty directory" "$applied" \
    'command: ["python3", "-m", "http.server", "8080", "--directory", "/srv"]'
  assert_contains "mounted from an emptyDir" "$applied" "  volumes:
    - name: empty
      emptyDir: {}"
  assert_contains "the admin Secret comes from a file" "$(stub_calls kubectl)" \
    "create secret generic kolla-probe-admin -n kolla-probe --from-file=password=$KOLLA_WORK/secret-kolla-probe-admin"
}

@test "rabbitmq with Keystone running alone says rabbitmq_left_out=yes" {
  run_probe rabbitmq
  assert_eq "exits 0" "0" "$status"
  assert_eq "rabbitmq.txt" "rabbitmq_container=absent
notification_driver=noop
keystone_health=healthy
amqp_error_lines=0
token_issue=ok
rabbitmq_left_out=yes" "$(cat "$KOLLA_OUT/rabbitmq.txt")"
}

@test "rabbitmq with a rabbitmq container present says rabbitmq_left_out=no" {
  stub_on docker '*ps -a --format {{.Names}}' --out 'keystone
rabbitmq'
  run_probe rabbitmq
  assert_eq "exits 1" "1" "$status"
  assert_contains "the container is present" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "rabbitmq_container=present"
  assert_contains "so RabbitMQ is not left out" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "rabbitmq_left_out=no"
}

@test "rabbitmq counts the ERROR lines that name amqp or rabbit" {
  stub_on docker '*exec keystone sh -c *' --out '2026-12-10 ERROR oslo.messaging._drivers.impl_rabbit [-] AMQP server unreachable
2026-12-10 ERROR keystone [-] something else
2026-12-10 WARNING oslo.messaging rabbit reconnect'
  run_probe rabbitmq
  assert_eq "exits 1" "1" "$status"
  assert_contains "one line counts" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "amqp_error_lines=1"
  assert_contains "so RabbitMQ is not left out" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "rabbitmq_left_out=no"
}

@test "rabbitmq with notifications on says rabbitmq_left_out=no" {
  stub_on docker '*exec keystone cat /etc/keystone/keystone.conf' --out '[oslo_messaging_notifications]
driver = messagingv2'
  run_probe rabbitmq
  assert_eq "exits 1" "1" "$status"
  assert_contains "the driver" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "notification_driver=messagingv2"
  assert_contains "so RabbitMQ is not left out" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "rabbitmq_left_out=no"
}

@test "rabbitmq with no notification driver set says unset and rabbitmq_left_out=no" {
  # A driver of another section does not count.
  stub_on docker '*exec keystone cat /etc/keystone/keystone.conf' --out '[DEFAULT]
debug = False

[identity]
driver = sql'
  run_probe rabbitmq
  assert_eq "exits 1" "1" "$status"
  assert_contains "the driver is unset" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "notification_driver=unset"
  assert_contains "so RabbitMQ is not left out" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "rabbitmq_left_out=no"
}

@test "rabbitmq with an unhealthy Keystone says rabbitmq_left_out=no" {
  stub_on docker '*inspect --format * keystone' --out unhealthy
  run_probe rabbitmq
  assert_eq "exits 1" "1" "$status"
  assert_contains "the health" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "keystone_health=unhealthy"
  assert_contains "so RabbitMQ is not left out" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "rabbitmq_left_out=no"
}

@test "rabbitmq with a token issue that fails says rabbitmq_left_out=no" {
  stub_on docker "$TOOLBOX token *" --out "fail${TAB}ProbeError: HTTP 401 from http://198.18.0.250:5000/v3/auth/tokens" --rc 1
  run_probe rabbitmq
  assert_eq "exits 1" "1" "$status"
  assert_contains "the token issue" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "token_issue=fail"
  assert_contains "so RabbitMQ is not left out" "$(cat "$KOLLA_OUT/rabbitmq.txt")" "rabbitmq_left_out=no"
}

@test "korc with K-ORC behaving as its source says writes six matching rows" {
  local commit
  commit="$(awk '$1 == "commit:" { print $2; exit }' "$PROJECT_ROOT/deploy/bases/operators/sources/k-orc.yaml")"
  run_probe korc
  assert_eq "exits 0" "0" "$status"
  assert_eq "the comment line names the K-ORC commit" \
    "# k-orc commit $commit (deploy/bases/operators/sources/k-orc.yaml)" "$(sed -n 1p "$KOLLA_OUT/korc.tsv")"
  assert_eq "six rows, all match" "Service${TAB}managed-delete${TAB}yes${TAB}absent${TAB}absent${TAB}match
Endpoint${TAB}managed-delete${TAB}yes${TAB}absent${TAB}absent${TAB}match
Service${TAB}managed-detach${TAB}yes${TAB}present${TAB}present${TAB}match
Endpoint${TAB}managed-detach${TAB}yes${TAB}present${TAB}present${TAB}match
Service${TAB}import-then-promote${TAB}yes${TAB}present${TAB}present${TAB}match
Endpoint${TAB}import-then-promote${TAB}yes${TAB}present${TAB}present${TAB}match" "$(korc_rows)"
}

@test "korc applies the CRs each case names" {
  run_probe korc
  assert_eq "exits 0" "0" "$status"
  local applied
  applied="$(cat "$STUB_DIR/state/applied")"
  assert_contains "the Region import of RegionOne" "$applied" "kind: Region
metadata:
  name: kolla-region
  namespace: kolla-probe
spec:
  cloudCredentialsRef:
    secretName: kolla-clouds-yaml
    cloudName: admin
  managementPolicy: unmanaged
  import:
    filter:
      name: RegionOne"
  assert_contains "managed-delete manages the seeded service" "$applied" "  name: kolla-managed-delete
  namespace: kolla-probe
spec:
  cloudCredentialsRef:
    secretName: kolla-clouds-yaml
    cloudName: admin
  managementPolicy: managed
  resource:
    name: managed-delete
    type: brownfield-kolla-managed-delete"
  assert_contains "managed-detach detaches on delete" "$applied" "  name: kolla-managed-detach
  namespace: kolla-probe
spec:
  cloudCredentialsRef:
    secretName: kolla-clouds-yaml
    cloudName: admin
  managementPolicy: managed
  managedOptions:
    onDelete: detach"
  assert_contains "the endpoint import filters on its service and region" "$applied" "  import:
    filter:
      interface: internal
      url: http://brownfield-kolla.invalid/import-then-promote
      serviceRef: kolla-itp-import
      regionRef: kolla-region"
  assert_before "the endpoint CR is deleted before its service" \
    "$(grep -n 'delete --timeout=180s -n kolla-probe endpoints.openstack.k-orc.cloud/kolla-managed-delete' "$STUB_DIR/calls.log" | sed -n '1s/:.*//p')" \
    "$(grep -n 'delete --timeout=180s -n kolla-probe services.openstack.k-orc.cloud/kolla-managed-delete' "$STUB_DIR/calls.log" | sed -n '1s/:.*//p')"
}

@test "korc with the managed-delete row still in Keystone writes differ and exits 1" {
  stub_on kubectl "$POD_EXEC exists * services svc-managed-delete" --out "ok${TAB}present"
  run_probe korc
  assert_eq "exits 1" "1" "$status"
  assert_eq "the Service row differs" "Service${TAB}managed-delete${TAB}yes${TAB}present${TAB}absent${TAB}differ" \
    "$(korc_rows | sed -n 1p)"
  assert_contains "an annotation says so" "$output" "::error::hack/ci-kolla-probe.sh: a K-ORC row differs"
}

@test "korc with a CR that never becomes Available writes timeout and exits 1" {
  stub_on kubectl 'wait --for=condition=Available --timeout=180s -n kolla-probe endpoints.openstack.k-orc.cloud/kolla-managed-detach' \
    --rc 1 --err 'error: timed out waiting for the condition on endpoints/kolla-managed-detach'
  run_probe korc
  assert_eq "exits 1" "1" "$status"
  assert_eq "the Endpoint row says timeout" "Endpoint${TAB}managed-detach${TAB}no${TAB}timeout${TAB}present${TAB}differ" \
    "$(korc_rows | sed -n 4p)"
  assert_contains "the CR is deleted without waiting" "$(stub_calls kubectl)" \
    "delete --wait=false -n kolla-probe endpoints.openstack.k-orc.cloud/kolla-managed-detach"
}

@test "korc with a delete that does not finish writes timeout for an adopted row" {
  stub_on kubectl 'delete --timeout=180s -n kolla-probe services.openstack.k-orc.cloud/kolla-managed-delete' \
    --rc 1 --err 'error: timed out waiting for the condition on services/kolla-managed-delete'
  run_probe korc
  assert_eq "exits 1" "1" "$status"
  assert_eq "the Service row says timeout" "Service${TAB}managed-delete${TAB}yes${TAB}timeout${TAB}absent${TAB}differ" \
    "$(korc_rows | sed -n 1p)"
}

@test "korc with a lookup that fails writes unknown" {
  stub_on kubectl "$POD_EXEC exists * endpoints ep-managed-detach" --rc 1 \
    --err 'error: unable to upgrade connection: container not found ("probe")'
  run_probe korc
  assert_eq "exits 1" "1" "$status"
  assert_eq "the Endpoint row says unknown" "Endpoint${TAB}managed-detach${TAB}yes${TAB}unknown${TAB}present${TAB}differ" \
    "$(korc_rows | sed -n 4p)"
  assert_contains "a warning names the lookup" "$output" "WARNING: looking up endpoints/ep-managed-detach failed"
}

@test "korc with a Region import that is not Available applies no Endpoint CR and waits for none" {
  stub_on kubectl 'wait --for=condition=Available --timeout=180s -n kolla-probe regions.openstack.k-orc.cloud/kolla-region' \
    --rc 1 --err 'error: timed out waiting for the condition on regions/kolla-region'
  run_probe korc
  assert_eq "exits 1" "1" "$status"
  assert_eq "the Endpoint rows read no-region, the Service rows go on" "Service${TAB}managed-delete${TAB}yes${TAB}absent${TAB}absent${TAB}match
Endpoint${TAB}managed-delete${TAB}no${TAB}no-region${TAB}absent${TAB}differ
Service${TAB}managed-detach${TAB}yes${TAB}present${TAB}present${TAB}match
Endpoint${TAB}managed-detach${TAB}no${TAB}no-region${TAB}present${TAB}differ
Service${TAB}import-then-promote${TAB}yes${TAB}present${TAB}present${TAB}match
Endpoint${TAB}import-then-promote${TAB}no${TAB}no-region${TAB}present${TAB}differ" "$(korc_rows)"
  assert_not_contains "no Endpoint CR is applied" "$(cat "$STUB_DIR/state/applied")" "kind: Endpoint"
  assert_eq "no Endpoint CR is waited for" "" "$(stub_calls_matching '^kubectl wait .* endpoints\.')"
  assert_contains "a warning says why" "$output" "WARNING: the Region import of RegionOne is not Available"
  assert_contains "the annotation names the Region" "$output" "timed out or lacks the Region; see korc.tsv"
}

@test "reach with a kind node without an address on the shared network fails the NodePort row" {
  stub_on docker 'inspect --format * cobaltcore-control-plane' --out ''
  run_probe reach
  assert_eq "exits 1" "1" "$status"
  assert_eq "the row names the network" \
    "target${TAB}nodeport${TAB}http://:31234/${TAB}fail${TAB}the kind node has no address on the network brownfield-kolla" \
    "$(grep "${TAB}nodeport${TAB}" "$KOLLA_OUT/reach.tsv")"
}

@test "korc with a service K-ORC created instead of adopting reports adopted no" {
  stub_on kubectl 'get -n kolla-probe services.openstack.k-orc.cloud/kolla-managed-detach -o jsonpath={.status.id}' --out 'svc-new'
  run_probe korc
  assert_eq "exits 0: the seeded row stays" "0" "$status"
  assert_eq "adopted is no" "Service${TAB}managed-detach${TAB}no${TAB}present${TAB}present${TAB}match" \
    "$(korc_rows | sed -n 3p)"
}

@test "korc with a promoted CR that reports another id than the import differs" {
  stub_on kubectl 'get -n kolla-probe services.openstack.k-orc.cloud/kolla-itp-managed -o jsonpath={.status.id}' --out 'svc-new'
  run_probe korc
  assert_eq "exits 1" "1" "$status"
  assert_eq "the Service row differs" "Service${TAB}import-then-promote${TAB}no${TAB}present${TAB}present${TAB}differ" \
    "$(korc_rows | sed -n 5p)"
}

@test "the admin password is on no command line" {
  run_probe reach
  run_probe rabbitmq
  run_probe korc
  assert_eq "no faked call carries it" "" "$(grep -rlF "$PASSWORD" "$STUB_DIR/calls" "$STUB_DIR/calls.log" || true)"
  assert_contains "the log masks it" "$output" "::add-mask::$PASSWORD"
  assert_eq "no measurement file holds it" "" "$(grep -rlF "$PASSWORD" "$KOLLA_OUT" || true)"
  local f
  for f in secret-kolla-probe-admin secret-kolla-clouds-yaml; do
    assert_file_exists "$KOLLA_WORK/$f"
    assert_eq "$f, which holds it, is mode 600" "600" \
      "$(stat -c %a "$KOLLA_WORK/$f" 2>/dev/null || stat -f %Lp "$KOLLA_WORK/$f")"
  done
}

@test "the probe program compiles and reports a bad call without a network" {
  require_tool python3
  local program
  program="$(sed -n "/^PROBE_PY=/,/^PY\$/p" "$PROBE_SH" | sed '1,2d;$d')"
  assert_contains "the program is found" "$program" "def main(argv):"
  run python3 -I - bogus <<<"$program"
  assert_eq "an unknown mode exits 2" "2" "$status"
  assert_eq "and says so" "fail${TAB}UsageError: unknown mode 'bogus'" "$output"
  run python3 -I - memcached 127.0.0.1 no-port <<<"$program"
  assert_eq "a check that raises exits 1" "1" "$status"
  assert_starts_with "and names the exception" "$output" "fail${TAB}ValueError: invalid literal for int()"
}

@test "the probe program's checks read real answers from loopback servers" {
  require_tool python3
  sed -n "/^PROBE_PY=/,/^PY\$/p" "$PROBE_SH" | sed '1,2d;$d' >"$BATS_TEST_TMPDIR/probe.py"
  # Serves a Keystone that knows the token t, a MySQL greeting and Memcached
  # on 127.0.0.1, then prints "<case><TAB><exit><TAB><line>" per check.
  cat >"$BATS_TEST_TMPDIR/harness.py" <<'PY'
import contextlib
import http.server
import io
import json
import os
import socket
import socketserver
import sys
import threading

os.environ["KOLLA_ADMIN_PASSWORD"] = "secret"
os.environ["no_proxy"] = os.environ["NO_PROXY"] = "*"
probe = {"__name__": "probe"}
with open(sys.argv[1]) as f:
    exec(compile(f.read(), "probe.py", "exec"), probe)


class Keystone(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, body=None, headers=()):
        data = b"" if body is None else json.dumps(body).encode()
        self.send_response(status)
        for key, value in headers:
            self.send_header(key, value)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/v3":
            return self.reply(200, {"version": {}})
        if self.headers.get("X-Auth-Token") != "t":
            return self.reply(401)
        self.reply({"/v3/services/here": 200, "/v3/services/gone": 404}.get(self.path, 500), {})

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/v3/auth/tokens":
            if body["auth"]["identity"]["password"]["user"]["password"] != "secret":
                return self.reply(401)
            return self.reply(201, {"token": {}}, [("X-Subject-Token", "t")])
        if self.headers.get("X-Auth-Token") != "t":
            return self.reply(401)
        if self.path == "/v3/services" and body["service"] == {"name": "x", "type": "brownfield-kolla-x", "enabled": True}:
            return self.reply(201, {"service": {"id": "s1"}})
        if self.path == "/v3/endpoints" and body["endpoint"] == {
            "service_id": "s1", "interface": "internal", "url": "http://x.invalid/", "region_id": "RegionOne"
        }:
            return self.reply(201, {"endpoint": {"id": "e1"}})
        self.reply(400)


class Greeting(socketserver.BaseRequestHandler):
    def handle(self):
        self.request.sendall(b"\x4a\x00\x00\x00\x0a8.0.11\x00" + b"\x01" * 20)


class Memcached(socketserver.BaseRequestHandler):
    def handle(self):
        if self.request.recv(64) == b"version\r\n":
            self.request.sendall(b"VERSION 1.6.24\r\n")


def serve(server):
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server.server_address[1]


def check(case, *argv):
    out = io.StringIO()
    with contextlib.redirect_stdout(out):
        rc = probe["main"](list(argv))
    print("%s\t%d\t%s" % (case, rc, out.getvalue().rstrip("\n")))


auth = "http://127.0.0.1:%d/v3" % serve(http.server.ThreadingHTTPServer(("127.0.0.1", 0), Keystone))
mysql = str(serve(socketserver.ThreadingTCPServer(("127.0.0.1", 0), Greeting)))
memcached = str(serve(socketserver.ThreadingTCPServer(("127.0.0.1", 0), Memcached)))
closed = socket.socket()
closed.bind(("127.0.0.1", 0))
closed_port = closed.getsockname()[1]
closed.close()

check("version", "http-get", auth)
check("not-200", "http-get", auth + "/nowhere")
check("token", "token", auth)
check("service-create", "service-create", auth, "x", "brownfield-kolla-x")
check("endpoint-create", "endpoint-create", auth, "s1", "http://x.invalid/", "RegionOne")
check("present", "exists", auth, "services", "here")
check("absent", "exists", auth, "services", "gone")
check("error", "exists", auth, "services", "err")
check("greeting", "greeting", "127.0.0.1", mysql)
check("memcached", "memcached", "127.0.0.1", memcached)
check("refused", "http-get", "http://127.0.0.1:%d/" % closed_port)
PY
  run python3 -I "$BATS_TEST_TMPDIR/harness.py" "$BATS_TEST_TMPDIR/probe.py"
  assert_eq "the harness exits 0" "0" "$status"
  assert_eq "each check reads the answer it gets" "version${TAB}0${TAB}ok${TAB}HTTP 200
not-200${TAB}1${TAB}fail${TAB}ProbeError: HTTP 401, expected 200
token${TAB}0${TAB}ok${TAB}HTTP 201
service-create${TAB}0${TAB}ok${TAB}s1
endpoint-create${TAB}0${TAB}ok${TAB}e1
present${TAB}0${TAB}ok${TAB}present
absent${TAB}0${TAB}ok${TAB}absent
error${TAB}1${TAB}fail${TAB}ProbeError: HTTP 500 reading services/err
greeting${TAB}0${TAB}ok${TAB}server 8.0.11
memcached${TAB}0${TAB}ok${TAB}VERSION 1.6.24" "$(sed '$d' <<<"$output")"
  # The errno text differs between kernels; the URLError is unwrapped.
  assert_starts_with "a closed port names the refused connection" "$(tail -n 1 <<<"$output")" \
    "refused${TAB}1${TAB}fail${TAB}ConnectionRefusedError: "
}
