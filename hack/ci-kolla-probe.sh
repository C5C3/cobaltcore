#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-probe.sh — Probe the Kolla-Ansible Keystone that
# hack/ci-kolla-deploy.sh deployed for the brownfield Kolla leg (#1951).
#
# Three probes answer the questions of #1943 that a deployment alone does not:
#
#   reach     Whether a pod in kind reaches Keystone, ProxySQL, MariaDB and
#             Memcached on the target, and whether the target reaches a
#             NodePort Service in kind. Writes reach.tsv, one row
#             <direction><TAB><target><TAB><address><TAB><ok|fail><TAB><detail>:
#             from the pod kolla-probe a GET of http://<VIP>:5000/v3, a
#             password login of admin (201), the server greeting of ProxySQL
#             at <VIP>:3306 and of MariaDB at <API address>:3306, and
#             Memcached's `version` at <API address>:11211; from
#             kolla_toolbox, which shares the target's network namespace, a
#             GET of the NodePort Service kolla-http at the kind node's
#             address on the network brownfield-kolla, and of its ClusterIP. The
#             ClusterIP row shows whether a route would be needed and does not
#             fail the probe; any other failed row does.
#   rabbitmq  Whether Keystone runs without RabbitMQ. Writes rabbitmq.txt with
#             rabbitmq_container, notification_driver (from the keystone.conf
#             Kolla-Ansible rendered), keystone_health, amqp_error_lines (ERROR
#             lines of the Keystone logs that name amqp or rabbit),
#             token_issue, and rabbitmq_left_out=yes only when the container
#             is absent, the driver is noop, Keystone is healthy, the count is
#             0 and a token issue succeeds. Fails on rabbitmq_left_out=no.
#   korc      Whether K-ORC deletes a Keystone row it adopted when its CR is
#             deleted (#1949). For each case it seeds a service of a type of
#             its own and one internal endpoint, then runs the case for
#             Service and Endpoint:
#               managed-delete       managed CRs matching the seeded rows;
#                                    expected absent after the delete
#               managed-detach       the same with onDelete: detach;
#                                    expected present
#               import-then-promote  unmanaged imports, deleted, then managed
#                                    CRs with onDelete: detach; expected
#                                    present, with the id the import reported
#             Writes korc.tsv: a comment line naming the K-ORC commit CI
#             deploys, then one row <kind><TAB><case><TAB><adopted yes|no>
#             <TAB><row after delete present|absent|timeout|unknown|no-region>
#             <TAB><expected><TAB><match|differ>. adopted is yes when the CR's
#             status.id is the seeded row's id. A CR not Available within 180
#             seconds is `timeout`. Every Endpoint CR names the import of the
#             Region RegionOne; when that import is not Available, no Endpoint
#             CR is applied and the Endpoint rows read `no-region` at once
#             instead of each waiting for a CR that cannot resolve. Fails on
#             any row but a match.
#
# The probes read $KOLLA_WORK/target.env as data and reach the target's Docker
# as `docker exec brownfield-kolla-host docker`. Every check runs one Python
# program, PROBE_PY below, on its stdin, in the pod or in kolla_toolbox; it
# takes the admin password from its environment, so the password never
# appears on a command line. The Secrets that carry it are created from
# mode-600 files. All Kubernetes objects live in the namespace brownfield-kolla,
# which goes with the kind cluster.
#
# Optional env vars:
#   KOLLA_OUT     — measurement directory (default: _output/brownfield-kolla)
#   KOLLA_WORK    — working directory holding target.env (default:
#                   ${RUNNER_TEMP:-/tmp}/brownfield-kolla)
#   KIND_CLUSTER  — kind cluster (default: cobaltcore)
#   KORC_SOURCE   — Flux GitRepository manifest holding the K-ORC commit
#                   (default: deploy/bases/operators/sources/k-orc.yaml)
#   WAIT_TIMEOUT  — wait for a pod or a K-ORC CR (default: 180s)
#
# Usage:
#   hack/ci-kolla-probe.sh <reach|rabbitmq|korc>
#
# Exit codes:
#   0 — every check of the probe answered as expected
#   1 — a check failed, or target.env is missing
#   2 — usage error

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
# shellcheck source=hack/ci-kolla-common.sh
source "${SCRIPT_DIR}/ci-kolla-common.sh"

NAMESPACE="kolla-probe"
PROBE_IMAGE="ghcr.io/c5c3/keystone:2026.1"
ORC_GROUP="openstack.k-orc.cloud"
REGION_CR="kolla-region"
KORC_SOURCE_DEFAULT="deploy/bases/operators/sources/k-orc.yaml"

KOLLA_OUT="${KOLLA_OUT:-${KOLLA_OUT_DEFAULT}}"
KORC_SOURCE="${KORC_SOURCE:-${REPO_ROOT}/${KORC_SOURCE_DEFAULT}}"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-180s}"
TAB=$'\t'
# Length of the detail of a check row; one_line in PROBE_PY cuts at 200 too.
DETAIL_MAX=200

# Set by main and read_target_env.
PROBE=""
API_ADDRESS=""
VIP=""
AUTH_URL=""
# Set by probe_korc: yes once the Region import is Available.
REGION_AVAILABLE=no

PROBE_PY="$(
  cat <<'PY'
"""Checks of hack/ci-kolla-probe.sh, run in a pod or in kolla_toolbox.

Usage: python3 - <mode> <argument>..., with this program on stdin. Prints one
line, "ok<TAB><detail>" or "fail<TAB><exception>: <message>", and exits 0 or 1;
an unknown mode exits 2. The admin password comes from the environment
variable KOLLA_ADMIN_PASSWORD, never from an argument.
"""

import json
import os
import socket
import sys
import urllib.error
import urllib.request

TIMEOUT = 10


class ProbeError(Exception):
    """An answer that arrived but is not the expected one."""


def one_line(text):
    """Return the text on one line without tabs, at most 200 characters."""
    return " ".join(str(text).split())[:200]


def request(method, url, body=None, token=None):
    """Send an HTTP request and return the status, the response headers and the body."""
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Accept", "application/json")
    if data is not None:
        req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("X-Auth-Token", token)
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT) as resp:
            return resp.status, resp.headers, resp.read()
    except urllib.error.HTTPError as err:
        return err.code, err.headers, err.read()


def issue_token(auth_url):
    """Issue a token for admin, scoped to the project admin."""
    body = {
        "auth": {
            "identity": {
                "methods": ["password"],
                "password": {
                    "user": {
                        "name": "admin",
                        "domain": {"name": "Default"},
                        "password": os.environ["KOLLA_ADMIN_PASSWORD"],
                    }
                },
            },
            "scope": {"project": {"name": "admin", "domain": {"name": "Default"}}},
        }
    }
    status, headers, _ = request("POST", auth_url + "/auth/tokens", body)
    if status != 201:
        raise ProbeError("HTTP %d from %s/auth/tokens" % (status, auth_url))
    return headers["X-Subject-Token"]


def http_get(url):
    """GET the URL and raise ProbeError unless the status is 200."""
    status, _, _ = request("GET", url)
    if status != 200:
        raise ProbeError("HTTP %d, expected 200" % status)
    return "HTTP %d" % status


def token(auth_url):
    """Log admin in with the password."""
    issue_token(auth_url)
    return "HTTP 201"


def greeting(host, port):
    """Read the server greeting of a MySQL protocol server."""
    with socket.create_connection((host, int(port)), timeout=TIMEOUT) as sock:
        sock.settimeout(TIMEOUT)
        data = sock.recv(256)
    if len(data) < 6:
        raise ProbeError("no server greeting, %d bytes" % len(data))
    if data[4] == 10:
        return "server " + data[5:].split(b"\0", 1)[0].decode("ascii", "replace")
    return "packet %r" % data[4:40]


def memcached(host, port):
    """Ask Memcached for its version."""
    with socket.create_connection((host, int(port)), timeout=TIMEOUT) as sock:
        sock.settimeout(TIMEOUT)
        sock.sendall(b"version\r\n")
        data = sock.recv(256).decode("ascii", "replace").strip()
    if not data.startswith("VERSION "):
        raise ProbeError("answer %r" % data[:60])
    return data


def create(auth_url, collection, entity):
    """Create a Keystone entity and return its id."""
    tok = issue_token(auth_url)
    singular = collection[:-1]
    status, _, raw = request("POST", "%s/%s" % (auth_url, collection), {singular: entity}, tok)
    if status != 201:
        raise ProbeError("HTTP %d creating a %s" % (status, singular))
    return json.loads(raw)[singular]["id"]


def service_create(auth_url, name, service_type):
    """Create a service and return its id."""
    return create(auth_url, "services", {"name": name, "type": service_type, "enabled": True})


def endpoint_create(auth_url, service_id, url, region):
    """Create an internal endpoint and return its id."""
    entity = {"service_id": service_id, "interface": "internal", "url": url, "region_id": region}
    return create(auth_url, "endpoints", entity)


def exists(auth_url, collection, entity_id):
    """Return present or absent for a Keystone service or endpoint."""
    tok = issue_token(auth_url)
    status, _, _ = request("GET", "%s/%s/%s" % (auth_url, collection, entity_id), token=tok)
    if status == 200:
        return "present"
    if status == 404:
        return "absent"
    raise ProbeError("HTTP %d reading %s/%s" % (status, collection, entity_id))


MODES = {
    "http-get": http_get,
    "token": token,
    "greeting": greeting,
    "memcached": memcached,
    "service-create": service_create,
    "endpoint-create": endpoint_create,
    "exists": exists,
}


def main(argv):
    """Run one check and print its line."""
    if not argv or argv[0] not in MODES:
        print("fail\tUsageError: unknown mode %r" % (argv[0] if argv else ""))
        return 2
    try:
        detail = MODES[argv[0]](*argv[1:])
    # Every failure of a check is its result: the row names the exception.
    except Exception as err:
        if isinstance(err, urllib.error.URLError) and isinstance(err.reason, Exception):
            err = err.reason
        print("fail\t%s: %s" % (type(err).__name__, one_line(err)))
        return 1
    print("ok\t" + one_line(detail))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
PY
)"

# ---------------------------------------------------------------------------
# fail <message> — Report a failed probe and exit 1.
# ---------------------------------------------------------------------------
fail() {
  echo "::error::hack/ci-kolla-probe.sh: $*" >&2
  exit 1
}

# ---------------------------------------------------------------------------
# usage_error <message> — Report a usage error and exit 2.
# ---------------------------------------------------------------------------
usage_error() {
  echo "::error::hack/ci-kolla-probe.sh: $*; usage: hack/ci-kolla-probe.sh <reach|rabbitmq|korc>" >&2
  exit 2
}

# ---------------------------------------------------------------------------
# read_target_env — Read target.env as data and check what it holds.
# ---------------------------------------------------------------------------
read_target_env() {
  local file="${KOLLA_WORK}/target.env" key value ipv4='^[0-9]{1,3}(\.[0-9]{1,3}){3}$'
  [[ -f "${file}" ]] || fail "${file} is missing; hack/ci-kolla-deploy.sh writes it"
  KOLLA_ADMIN_PASSWORD=""
  while IFS='=' read -r key value || [[ -n "${key}" ]]; do
    case "${key}" in
      KOLLA_API_ADDRESS) API_ADDRESS="${value}" ;;
      KOLLA_VIP) VIP="${value}" ;;
      KOLLA_ADMIN_PASSWORD) KOLLA_ADMIN_PASSWORD="${value}" ;;
    esac
  done <"${file}"
  [[ "${API_ADDRESS}" =~ ${ipv4} && "${VIP}" =~ ${ipv4} && -n "${KOLLA_ADMIN_PASSWORD}" ]] ||
    fail "${file} lacks KOLLA_API_ADDRESS, KOLLA_VIP or KOLLA_ADMIN_PASSWORD"
  echo "::add-mask::${KOLLA_ADMIN_PASSWORD}"
  export KOLLA_ADMIN_PASSWORD
  AUTH_URL="http://${VIP}:5000/v3"
}

# ---------------------------------------------------------------------------
# target_docker [-i] <args…> — The Docker of the target. The outer docker exec
# passes stdin and the password on.
# ---------------------------------------------------------------------------
target_docker() {
  docker exec -i -e KOLLA_ADMIN_PASSWORD "${KOLLA_TARGET}" docker "$@"
}

# ---------------------------------------------------------------------------
# pod_check <mode> <args…> — Run a check of PROBE_PY in the pod kolla-probe.
# target_check <mode> <args…> — Run it in kolla_toolbox on the target.
# ---------------------------------------------------------------------------
pod_check() {
  kubectl exec -i -n "${NAMESPACE}" kolla-probe -- python3 - "$@" <<<"${PROBE_PY}"
}

target_check() {
  target_docker exec -i -e KOLLA_ADMIN_PASSWORD kolla_toolbox python3 - "$@" <<<"${PROBE_PY}"
}

# ---------------------------------------------------------------------------
# check <command…> — Print the check's line, "ok<TAB><detail>", or
# "fail<TAB><detail>" when the check failed or its command could not run.
# ---------------------------------------------------------------------------
check() {
  local out rc=0 err="${KOLLA_WORK}/check.err"
  out="$("$@" 2>"${err}")" || rc=$?
  if ((rc == 0)) && [[ "${out}" == "ok${TAB}"* ]]; then
    printf '%s\n' "${out%%$'\n'*}"
    return 0
  fi
  if [[ "${out}" == "fail${TAB}"* ]]; then
    out="${out#"fail${TAB}"}"
  else
    out="${out} $(cat "${err}" 2>/dev/null || true)"
  fi
  out="$(tr -s '\t\n ' '   ' <<<"${out}")"
  out="${out#"${out%%[![:space:]]*}"}"
  out="${out%"${out##*[![:space:]]}"}"
  out="${out:-no output, exit ${rc}}"
  printf 'fail\t%s\n' "${out:0:DETAIL_MAX}"
}

# ---------------------------------------------------------------------------
# secret_from_file <name> <key> <content> — Create or update a Secret from a
# mode-600 file in KOLLA_WORK, so its content is on no command line.
# ---------------------------------------------------------------------------
secret_from_file() {
  local file="${KOLLA_WORK}/secret-$1"
  (
    umask 077
    printf '%s' "$3" >"${file}"
  )
  kubectl create secret generic "$1" -n "${NAMESPACE}" --from-file="$2=${file}" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
}

# ---------------------------------------------------------------------------
# ensure_probe_pods — The namespace, the pod kolla-probe that runs the
# checks, and the pod kolla-http behind the NodePort Service kolla-http.
# ---------------------------------------------------------------------------
ensure_probe_pods() {
  log "Creating the probe pods in ${NAMESPACE}"
  kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  secret_from_file kolla-probe-admin password "${KOLLA_ADMIN_PASSWORD}"
  kubectl apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: kolla-probe
  namespace: ${NAMESPACE}
spec:
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 42424
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: probe
      image: ${PROBE_IMAGE}
      command: ["python3", "-c", "import time; time.sleep(86400)"]
      env:
        - name: KOLLA_ADMIN_PASSWORD
          valueFrom:
            secretKeyRef:
              name: kolla-probe-admin
              key: password
      resources:
        requests:
          cpu: 10m
          memory: 32Mi
        limits:
          memory: 128Mi
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
---
apiVersion: v1
kind: Pod
metadata:
  name: kolla-http
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: kolla-http
spec:
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 42424
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: http
      image: ${PROBE_IMAGE}
      # An empty directory: the probe needs a 200 on GET / and nothing more.
      command: ["python3", "-m", "http.server", "8080", "--directory", "/srv"]
      ports:
        - containerPort: 8080
      volumeMounts:
        - name: empty
          mountPath: /srv
          readOnly: true
      resources:
        requests:
          cpu: 10m
          memory: 32Mi
        limits:
          memory: 128Mi
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
  volumes:
    - name: empty
      emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: kolla-http
  namespace: ${NAMESPACE}
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: kolla-http
  ports:
    - port: 8080
      targetPort: 8080
EOF
  kubectl wait --for=condition=Ready --timeout="${WAIT_TIMEOUT}" -n "${NAMESPACE}" \
    pod/kolla-probe pod/kolla-http >/dev/null || fail "the probe pods are not Ready after ${WAIT_TIMEOUT}"
}

# ---------------------------------------------------------------------------
# reach_row <direction> <target> <address> <command…> — Run the check and
# append its row to reach.tsv.
# ---------------------------------------------------------------------------
reach_row() {
  local result
  result="$(check "${@:4}")"
  printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "${result}" | tee -a "${KOLLA_OUT}/reach.tsv"
}

probe_reach() {
  local network="${KOLLA_NETWORK}" node_ip node_port cluster_ip url
  ensure_probe_pods
  node_ip="$(docker inspect --format "{{with index .NetworkSettings.Networks \"${network}\"}}{{.IPAddress}}{{end}}" \
    "${KIND_CLUSTER}-control-plane")" || fail "the kind node ${KIND_CLUSTER}-control-plane cannot be inspected"
  node_port="$(kubectl get svc kolla-http -n "${NAMESPACE}" -o jsonpath='{.spec.ports[0].nodePort}')" ||
    fail "the Service kolla-http has no NodePort"
  cluster_ip="$(kubectl get svc kolla-http -n "${NAMESPACE}" -o jsonpath='{.spec.clusterIP}')" ||
    fail "the Service kolla-http has no ClusterIP"

  : >"${KOLLA_OUT}/reach.tsv"
  reach_row pod keystone-version "${AUTH_URL}" pod_check http-get "${AUTH_URL}"
  reach_row pod keystone-token "${AUTH_URL}/auth/tokens" pod_check token "${AUTH_URL}"
  reach_row pod proxysql "${VIP}:3306" pod_check greeting "${VIP}" 3306
  reach_row pod mariadb "${API_ADDRESS}:3306" pod_check greeting "${API_ADDRESS}" 3306
  reach_row pod memcached "${API_ADDRESS}:11211" pod_check memcached "${API_ADDRESS}" 11211
  url="http://${node_ip}:${node_port}/"
  if [[ -n "${node_ip}" ]]; then
    reach_row target nodeport "${url}" target_check http-get "${url}"
  else
    printf 'target\tnodeport\t%s\tfail\tthe kind node has no address on the network %s\n' "${url}" "${network}" |
      tee -a "${KOLLA_OUT}/reach.tsv"
  fi
  reach_row target clusterip "http://${cluster_ip}:8080/" target_check http-get "http://${cluster_ip}:8080/"

  if awk -F '\t' '$2 != "clusterip" && $4 != "ok" { bad = 1 } END { exit !bad }' "${KOLLA_OUT}/reach.tsv"; then
    fail "a reachability check failed; see reach.tsv"
  fi
}

# ---------------------------------------------------------------------------
# ini_value <section> <key> — Print the key's value in the section of the
# INI text on stdin, nothing when it is not set.
# ---------------------------------------------------------------------------
ini_value() {
  awk -v section="[$1]" -v key="$2" '
    /^[[:space:]]*\[/ { in_section = ($0 == section); next }
    in_section {
      line = $0
      sub(/^[[:space:]]+/, "", line)
      if (index(line, key) == 1) {
        rest = substr(line, length(key) + 1)
        if (rest ~ /^[[:space:]]*=/) {
          sub(/^[[:space:]]*=[[:space:]]*/, "", rest)
          sub(/[[:space:]]+$/, "", rest)
          print rest
          exit
        }
      }
    }
  '
}

probe_rabbitmq() {
  local names container=absent conf driver health logs amqp token_issue left_out=no
  names="$(target_docker ps -a --format '{{.Names}}')" || fail "the target's Docker cannot list its containers"
  if grep -qx rabbitmq <<<"${names}"; then
    container=present
  fi
  conf="$(target_docker exec keystone cat /etc/keystone/keystone.conf)" ||
    fail "the keystone container's keystone.conf cannot be read"
  driver="$(ini_value oslo_messaging_notifications driver <<<"${conf}")"
  health="$(target_docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' keystone)" ||
    fail "the keystone container cannot be inspected"
  logs="$(target_docker exec keystone sh -c 'cat /var/log/kolla/keystone/*.log 2>/dev/null || true')" ||
    fail "the Keystone logs cannot be read"
  amqp="$(grep 'ERROR' <<<"${logs}" | grep -ciE 'amqp|rabbit' || true)"
  token_issue="$(check target_check token "${AUTH_URL}")"
  token_issue="${token_issue%%"${TAB}"*}"
  if [[ "${container}" == absent && "${driver}" == noop && "${health}" == healthy &&
    "${amqp}" == 0 && "${token_issue}" == ok ]]; then
    left_out=yes
  fi
  {
    echo "rabbitmq_container=${container}"
    echo "notification_driver=${driver:-unset}"
    echo "keystone_health=${health}"
    echo "amqp_error_lines=${amqp}"
    echo "token_issue=${token_issue}"
    echo "rabbitmq_left_out=${left_out}"
  } | tee "${KOLLA_OUT}/rabbitmq.txt"
  [[ "${left_out}" == yes ]] || fail "RabbitMQ is not left out; see rabbitmq.txt"
}

# ---------------------------------------------------------------------------
# apply_cr <kind> <name> <managed|unmanaged> <onDelete> <body> — Apply a
# K-ORC CR whose resource or import block is <body>, indented under spec.
# ---------------------------------------------------------------------------
apply_cr() {
  local options=""
  if [[ "$4" == detach ]]; then
    options="
  managedOptions:
    onDelete: detach"
  fi
  kubectl apply -f - >/dev/null <<EOF
apiVersion: ${ORC_GROUP}/v1alpha1
kind: $1
metadata:
  name: $2
  namespace: ${NAMESPACE}
spec:
  cloudCredentialsRef:
    secretName: kolla-clouds-yaml
    cloudName: admin
  managementPolicy: $3${options}
$5
EOF
}

# apply_service <name> <managed|unmanaged> <onDelete> <case> — The Service CR
# of a case: the resource of the seeded row, or an import of it.
apply_service() {
  if [[ "$2" == managed ]]; then
    apply_cr Service "$1" managed "$3" "  resource:
    name: $4
    type: brownfield-kolla-$4
    enabled: true"
  else
    apply_cr Service "$1" unmanaged "" "  import:
    filter:
      name: $4
      type: brownfield-kolla-$4"
  fi
}

# apply_endpoint <name> <managed|unmanaged> <onDelete> <case> <service CR> —
# The Endpoint CR of a case under the Service CR and the Region import.
apply_endpoint() {
  if [[ "$2" == managed ]]; then
    apply_cr Endpoint "$1" managed "$3" "  resource:
    interface: internal
    url: http://brownfield-kolla.invalid/$4
    serviceRef: $5
    regionRef: ${REGION_CR}"
  else
    apply_cr Endpoint "$1" unmanaged "" "  import:
    filter:
      interface: internal
      url: http://brownfield-kolla.invalid/$4
      serviceRef: $5
      regionRef: ${REGION_CR}"
  fi
}

# ---------------------------------------------------------------------------
# cr_lifecycle <plural> <name> <seeded id> — Wait for the CR to be Available,
# read its status.id, delete it and look the seeded row up. Sets CR_ID and
# CR_AFTER: present, absent, unknown (the lookup failed) or timeout.
# ---------------------------------------------------------------------------
cr_lifecycle() {
  local ref="$1.${ORC_GROUP}/$2" found
  CR_ID=""
  CR_AFTER=timeout
  if ! kubectl wait --for=condition=Available --timeout="${WAIT_TIMEOUT}" -n "${NAMESPACE}" "${ref}" >/dev/null; then
    log "WARNING: ${ref} is not Available after ${WAIT_TIMEOUT}"
    kubectl delete --wait=false -n "${NAMESPACE}" "${ref}" >/dev/null 2>&1 || true
    return 0
  fi
  CR_ID="$(kubectl get -n "${NAMESPACE}" "${ref}" -o jsonpath='{.status.id}')" || CR_ID=""
  if ! kubectl delete --timeout="${WAIT_TIMEOUT}" -n "${NAMESPACE}" "${ref}" >/dev/null; then
    log "WARNING: deleting ${ref} did not finish within ${WAIT_TIMEOUT}"
    return 0
  fi
  found="$(check pod_check exists "${AUTH_URL}" "$1" "$3")"
  case "${found}" in
    "ok${TAB}present") CR_AFTER=present ;;
    "ok${TAB}absent") CR_AFTER=absent ;;
    *)
      log "WARNING: looking up $1/$3 failed: ${found#*"${TAB}"}"
      CR_AFTER=unknown
      ;;
  esac
}

# ---------------------------------------------------------------------------
# seed <case> — Create the case's service and internal endpoint in Keystone.
# Sets SEED_SERVICE and SEED_ENDPOINT.
# ---------------------------------------------------------------------------
seed() {
  local out
  out="$(check pod_check service-create "${AUTH_URL}" "$1" "brownfield-kolla-$1")"
  [[ "${out}" == "ok${TAB}"* ]] || fail "seeding the service of $1 failed: ${out#*"${TAB}"}"
  SEED_SERVICE="${out#*"${TAB}"}"
  out="$(check pod_check endpoint-create "${AUTH_URL}" "${SEED_SERVICE}" "http://brownfield-kolla.invalid/$1" RegionOne)"
  [[ "${out}" == "ok${TAB}"* ]] || fail "seeding the endpoint of $1 failed: ${out#*"${TAB}"}"
  SEED_ENDPOINT="${out#*"${TAB}"}"
  log "Seeded $1: service ${SEED_SERVICE}, endpoint ${SEED_ENDPOINT}"
}

# ---------------------------------------------------------------------------
# korc_row <kind> <case> <CR id> <seeded id> <after> <expected> <extra> —
# Append a row to korc.tsv. <extra> is "yes" when a condition of the case
# beyond the row's presence holds.
# ---------------------------------------------------------------------------
korc_row() {
  local adopted=no match=differ
  if [[ -n "$3" && "$3" == "$4" ]]; then
    adopted=yes
  fi
  if [[ "$5" == "$6" && "$7" == yes ]]; then
    match=match
  fi
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "${adopted}" "$5" "$6" "${match}" |
    tee -a "${KOLLA_OUT}/korc.tsv"
}

# ---------------------------------------------------------------------------
# endpoint_lifecycle <name> <managed|unmanaged> <onDelete> <case> <service CR>
# — Apply the case's Endpoint CR and run cr_lifecycle on it. Without an
# Available Region import the CR could never resolve, so none is applied and
# CR_AFTER is no-region at once.
# ---------------------------------------------------------------------------
endpoint_lifecycle() {
  if [[ "${REGION_AVAILABLE}" != yes ]]; then
    CR_ID=""
    CR_AFTER=no-region
    return 0
  fi
  apply_endpoint "$@"
  cr_lifecycle endpoints "$1" "${SEED_ENDPOINT}"
}

# korc_managed <case> <onDelete> — The cases managed-delete and managed-detach.
korc_managed() {
  local name="kolla-$1" expected=absent ep_id ep_after
  [[ "$2" != detach ]] || expected=present
  seed "$1"
  apply_service "${name}" managed "$2" "$1"
  # The endpoint goes first: deleting a service deletes its endpoints.
  endpoint_lifecycle "${name}" managed "$2" "$1" "${name}"
  ep_id="${CR_ID}"
  ep_after="${CR_AFTER}"
  cr_lifecycle services "${name}" "${SEED_SERVICE}"
  korc_row Service "$1" "${CR_ID}" "${SEED_SERVICE}" "${CR_AFTER}" "${expected}" yes
  korc_row Endpoint "$1" "${ep_id}" "${SEED_ENDPOINT}" "${ep_after}" "${expected}" yes
}

# korc_import_then_promote — Import the seeded rows, delete the imports, then
# manage the rows with onDelete: detach under new CRs.
korc_import_then_promote() {
  local case=import-then-promote import=kolla-itp-import managed=kolla-itp-managed
  local import_ep import_svc ep_id ep_after same_svc=no same_ep=no
  seed "${case}"
  apply_service "${import}" unmanaged "" "${case}"
  endpoint_lifecycle "${import}" unmanaged "" "${case}" "${import}"
  import_ep="${CR_ID}"
  cr_lifecycle services "${import}" "${SEED_SERVICE}"
  import_svc="${CR_ID}"

  apply_service "${managed}" managed detach "${case}"
  endpoint_lifecycle "${managed}" managed detach "${case}" "${managed}"
  ep_id="${CR_ID}"
  ep_after="${CR_AFTER}"
  cr_lifecycle services "${managed}" "${SEED_SERVICE}"
  if [[ -n "${import_svc}" && "${CR_ID}" == "${import_svc}" ]]; then
    same_svc=yes
  fi
  if [[ -n "${import_ep}" && "${ep_id}" == "${import_ep}" ]]; then
    same_ep=yes
  fi
  korc_row Service "${case}" "${CR_ID}" "${SEED_SERVICE}" "${CR_AFTER}" present "${same_svc}"
  korc_row Endpoint "${case}" "${ep_id}" "${SEED_ENDPOINT}" "${ep_after}" present "${same_ep}"
}

probe_korc() {
  local commit
  commit="$(awk '$1 == "commit:" { print $2; exit }' "${KORC_SOURCE}" 2>/dev/null || true)"
  [[ "${commit}" =~ ^[0-9a-f]{40}$ ]] || fail "${KORC_SOURCE} pins no K-ORC commit"
  ensure_probe_pods
  secret_from_file kolla-clouds-yaml clouds.yaml "clouds:
  admin:
    auth:
      auth_url: ${AUTH_URL}
      username: admin
      password: ${KOLLA_ADMIN_PASSWORD}
      project_name: admin
      user_domain_name: Default
      project_domain_name: Default
    region_name: RegionOne
    interface: internal
    identity_api_version: 3
"
  apply_cr Region "${REGION_CR}" unmanaged "" "  import:
    filter:
      name: RegionOne"
  if kubectl wait --for=condition=Available --timeout="${WAIT_TIMEOUT}" -n "${NAMESPACE}" \
    "regions.${ORC_GROUP}/${REGION_CR}" >/dev/null; then
    REGION_AVAILABLE=yes
  else
    log "WARNING: the Region import of RegionOne is not Available; no Endpoint CR is applied, and the Endpoint rows read no-region"
  fi

  printf '# k-orc commit %s (%s)\n' "${commit}" "${KORC_SOURCE_DEFAULT}" >"${KOLLA_OUT}/korc.tsv"
  korc_managed managed-delete delete
  korc_managed managed-detach detach
  korc_import_then_promote

  if awk -F '\t' '!/^#/ && $6 != "match" { bad = 1 } END { exit !bad }' "${KOLLA_OUT}/korc.tsv"; then
    fail "a K-ORC row differs from what K-ORC's source says, timed out or lacks the Region; see korc.tsv"
  fi
}

main() {
  case "${1:-}" in
    reach | rabbitmq | korc) PROBE="$1" ;;
    "") usage_error "no probe named" ;;
    *) usage_error "unknown probe '$1'" ;;
  esac
  [[ "$#" -eq 1 ]] || usage_error "one argument only"

  read_target_env
  mkdir -p "${KOLLA_OUT}"
  "probe_${PROBE}"
}

main "$@"
