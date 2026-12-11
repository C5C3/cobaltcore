#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Helpers of the brownfield Kolla suite. The scripts of chainsaw-test.yaml
# source this file as ./lib.sh, since Chainsaw runs a script in the suite
# directory. Every function works in the namespace NS, which the sourcing
# script sets.

# wait_job <job> <timeout> — Poll both terminal conditions of the Job and print
# its log. Returns 0 when the Job completed, and 1 when it failed or reached
# neither condition within <timeout> seconds. `kubectl wait` watches one
# condition only, so a failed Job would sit out the whole timeout.
wait_job() {
  local job="$1" timeout="$2" deadline complete failed
  deadline=$(( $(date +%s) + timeout ))
  while true; do
    complete="$(kubectl get job "$job" -n "$NS" \
      -o "jsonpath={.status.conditions[?(@.type=='Complete')].status}" 2>/dev/null || true)"
    failed="$(kubectl get job "$job" -n "$NS" \
      -o "jsonpath={.status.conditions[?(@.type=='Failed')].status}" 2>/dev/null || true)"
    if [ "$complete" = "True" ]; then
      kubectl logs -n "$NS" "job/${job}" --tail=80 2>&1 || true
      echo "OK: job/${job} completed"; return 0
    fi
    if [ "$failed" = "True" ]; then
      kubectl logs -n "$NS" "job/${job}" --tail=80 2>&1 || true
      echo "ERROR: job/${job} failed"; return 1
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      kubectl logs -n "$NS" "job/${job}" --tail=80 2>&1 || true
      echo "ERROR: job/${job} neither completed nor failed within ${timeout}s"; return 1
    fi
    sleep 5
  done
}

# wait_gone <resource> <name> <timeout> — Poll until the object is gone.
# Returns 0 on an answer without the object, and 1 when <timeout> seconds
# pass without one. A kubectl error, such as a refused connection or a
# timeout, prints its message and is polled again: it is no answer.
wait_gone() {
  local res="$1" name="$2" timeout="$3" deadline out
  deadline=$(( $(date +%s) + timeout ))
  while true; do
    if out="$(kubectl get "$res" "$name" -n "$NS" --ignore-not-found -o name)" && [ -z "$out" ]; then
      echo "OK: ${res}/${name} is gone"; return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      echo "ERROR: ${res}/${name} is not gone after ${timeout}s"; return 1
    fi
    sleep 5
  done
}

# capture_inventory <file> — Run the Job kolla-inventory
# (06-inventory-job.yaml) and write the rows it lists to <file>, sorted.
# Returns 1 when the Job fails or lists nothing. The Job logs Kolla's admin in
# with its password, so a capture also shows that admin still gets a token.
capture_inventory() {
  local file="$1"
  kubectl delete job kolla-inventory -n "$NS" --ignore-not-found >/dev/null || return 1
  kubectl apply -f 06-inventory-job.yaml >/dev/null || return 1
  wait_job kolla-inventory 300 || return 1
  kubectl logs -n "$NS" job/kolla-inventory | sed -n 's/^@ //p' | LC_ALL=C sort >"$file"
  if [ ! -s "$file" ]; then
    echo "ERROR: the Job kolla-inventory listed no row"; return 1
  fi
  echo "OK: the inventory of the Kolla Keystone is in ${file}"
}

# keep_load_log — Write the load pod's log to KOLLA_OUT/load.log. The catch of
# every step from adopt on runs it, so a red run keeps the load's records.
keep_load_log() {
  case "${KOLLA_OUT:-}" in
    /*) ;;
    *) echo "WARN: KOLLA_OUT is no absolute path; the load log is not kept"; return 0 ;;
  esac
  mkdir -p "${KOLLA_OUT}"
  if kubectl logs brownfield-load -n "$NS" >"${KOLLA_OUT}/load.log" 2>/dev/null; then
    echo "The load log is in ${KOLLA_OUT}/load.log."
  else
    echo "WARN: the load pod has no log to keep"
  fi
}
