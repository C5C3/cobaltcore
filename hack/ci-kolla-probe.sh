#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# hack/ci-kolla-probe.sh — Probe the Kolla-Ansible Keystone that
# hack/ci-kolla-deploy.sh deployed for the brownfield Kolla leg (#1951).
#
# One probe, reach, checks that a pod in kind reaches Keystone, ProxySQL,
# MariaDB and Memcached on the target, and that the target reaches a NodePort
# Service in kind. It writes reach.tsv, six rows
# <direction><TAB><target><TAB><address><TAB><ok|fail><TAB><detail>: from the
# pod kolla-probe a GET of http://<VIP>:5000/v3 (keystone-version), a password
# login of admin (keystone-token, 201), the server greeting of ProxySQL at
# <VIP>:3306 (proxysql) and of MariaDB at <API address>:3306 (mariadb), and
# Memcached's `version` at <API address>:11211 (memcached); from
# kolla_toolbox, which shares the target's network namespace, a GET of the
# NodePort Service kolla-http at the kind node's address on the network
# brownfield-kolla (nodeport). The target reaches kind through a NodePort only
# (S2 of #1943), so no row reads a ClusterIP. The probe fails on any row that
# is not ok.
#
# The probe reads $KOLLA_WORK/target.env as data and reaches the target's
# Docker as `docker exec brownfield-kolla-host docker`. Every check runs one
# Python program, PROBE_PY below, on its stdin, in the pod or in
# kolla_toolbox; it takes the admin password from its environment, so the
# password never appears on a command line. The Secret that carries it is
# created from a mode-600 file. All Kubernetes objects live in the namespace
# kolla-probe, which goes with the kind cluster.
#
# Optional env vars:
#   KOLLA_OUT     — measurement directory (default: _output/brownfield-kolla)
#   KOLLA_WORK    — working directory holding target.env (default:
#                   ${RUNNER_TEMP:-/tmp}/brownfield-kolla)
#   KIND_CLUSTER  — kind cluster (default: cobaltcore)
#   WAIT_TIMEOUT  — wait for the probe pods (default: 180s)
#
# Usage:
#   hack/ci-kolla-probe.sh reach
#
# Exit codes:
#   0 — every check of the probe answered as expected
#   1 — a check failed, or target.env is missing
#   2 — usage error, any probe but reach among them

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/ci-kolla-common.sh
source "${SCRIPT_DIR}/ci-kolla-common.sh"

NAMESPACE="kolla-probe"
PROBE_IMAGE="ghcr.io/c5c3/keystone:2026.1"

KOLLA_OUT="${KOLLA_OUT:-${KOLLA_OUT_DEFAULT}}"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-180s}"
TAB=$'\t'
# Length of the detail of a check row; one_line in PROBE_PY cuts at 200 too.
DETAIL_MAX=200

# Set by read_target_env.
API_ADDRESS=""
VIP=""
AUTH_URL=""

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


def request(method, url, body=None):
    """Send an HTTP request and return the status and the response headers."""
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Accept", "application/json")
    if data is not None:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT) as resp:
            resp.read()
            return resp.status, resp.headers
    except urllib.error.HTTPError as err:
        return err.code, err.headers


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
    status, headers = request("POST", auth_url + "/auth/tokens", body)
    if status != 201:
        raise ProbeError("HTTP %d from %s/auth/tokens" % (status, auth_url))
    return headers["X-Subject-Token"]


def http_get(url):
    """GET the URL and raise ProbeError unless the status is 200."""
    status, _ = request("GET", url)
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


MODES = {
    "http-get": http_get,
    "token": token,
    "greeting": greeting,
    "memcached": memcached,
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
  echo "::error::hack/ci-kolla-probe.sh: $*; usage: hack/ci-kolla-probe.sh reach" >&2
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
  local network="${KOLLA_NETWORK}" node_ip node_port url
  ensure_probe_pods
  node_ip="$(docker inspect --format "{{with index .NetworkSettings.Networks \"${network}\"}}{{.IPAddress}}{{end}}" \
    "${KIND_CLUSTER}-control-plane")" || fail "the kind node ${KIND_CLUSTER}-control-plane cannot be inspected"
  node_port="$(kubectl get svc kolla-http -n "${NAMESPACE}" -o jsonpath='{.spec.ports[0].nodePort}')" ||
    fail "the Service kolla-http has no NodePort"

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

  if awk -F '\t' '$4 != "ok" { bad = 1 } END { exit !bad }' "${KOLLA_OUT}/reach.tsv"; then
    fail "a reachability check failed; see reach.tsv"
  fi
}

main() {
  case "${1:-}" in
    reach) ;;
    "") usage_error "no probe named" ;;
    *) usage_error "unknown probe '$1'" ;;
  esac
  [[ "$#" -eq 1 ]] || usage_error "one argument only"

  read_target_env
  mkdir -p "${KOLLA_OUT}"
  probe_reach
}

main "$@"
