#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
#
# audit-condition-coverage.sh — mechanical condition-coverage checks for
# every CobaltCore OpenStack operator that wires sub-reconciler instrumentation
# (discovered via operators/*/internal/controller/instrumentation.go):
#   K1  every condition type set in a NON-TEST reconcile_*.go (literal or
#       resolved conditionType<X>Ready constant) is registered in
#       subReconcilerConditionTypes; the bare aggregate "Ready" is exempt
#   K2  every conditionType<X>Ready constant is defined once and used in code
#   K3  every reconcile_*.go has a paired _test.go
#   K4  every condition type in the instrumentation map is documented
#   K5  every condition type referenced in docs is set in code — doc tokens
#       that are reason constants or Go helper names are classified, not failed
#   K6  every condition type referenced in the cross-operator page
#       docs/reference/target-clusters.md is set by some operator
#
# The per-operator doc corpus is docs/reference/<op>/*.md. Operators
# without a reference-doc directory skip K4/K5 with [INFO].
# docs/reference/target-clusters.md sits outside every per-operator
# corpus and names conditions of many operators, so K6 checks it once,
# against the union of all operators (and internal/common, where shared
# sub-reconcilers live).
#
# Defers Go-AST-aware checks to the existing per-operator drift-guard test:
#   TestSubReconcilerConditionTypesCoversAllNames
# Exit code 1 on [FAIL].

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
cd "${REPO_ROOT}"

FAIL_COUNT=0
fail() { echo "[FAIL] $*"; FAIL_COUNT=$((FAIL_COUNT + 1)); }
pass() { echo "[PASS] $*"; }
info() { echo "[INFO] $*"; }
hdr()  { echo; echo "=== $* ==="; }

# Discover instrumented operators.
OPERATORS=()
for instr in operators/*/internal/controller/instrumentation.go; do
  [[ -f "${instr}" ]] || continue
  op="${instr#operators/}"
  op="${op%%/*}"
  OPERATORS+=("${op}")
done

if [[ ${#OPERATORS[@]} -eq 0 ]]; then
  fail "no operators/*/internal/controller/instrumentation.go found"
  exit 1
fi
info "instrumented operators: ${OPERATORS[*]}"

# Resolve const ⇢ string from any *.go file in the given controller package.
# Accepts the bare aggregate value "Ready" as well as "<X>Ready".
resolve_const() {
  local dir="$1" name="$2"
  grep -hE "^[[:space:]]*(const[[:space:]]+)?${name}[[:space:]]*=[[:space:]]*\"[A-Za-z]*Ready\"" "${dir}"/*.go 2>/dev/null \
    | sed -nE "s/.*${name}[[:space:]]*=[[:space:]]*\"([A-Za-z]*Ready)\".*/\1/p" \
    | sed -n 1p
}

# classify_non_condition — decide what a doc token that is NOT a condition
# type actually is, so K5/K6 can explain it instead of calling it stale. The
# doc tables carry a Reason column beside the Type column, and prose names Go
# helpers, so both shapes reach the <X>Ready regex:
#   reason  — a reason constant (conditionReason<X> / Reason<X>), e.g. the
#             "ClusterNotReady"/"EndpointNotReady" rows in every Reason column
#   helper  — a Go function name, e.g. secrets.IsSecretStoreReady
# Prints the classification and returns 0 on a match, 1 when the token is
# genuinely unaccounted for (the caller then fails it as stale doc).
classify_non_condition() {
  local t="$1"
  if grep -rqE "(conditionReason|Reason)${t}\b" operators/*/internal/controller/ internal/common/ 2>/dev/null; then
    echo "reason"
    return 0
  fi
  if grep -rqE "func (\([^)]*\) )?${t}\(" internal/common/ operators/ 2>/dev/null; then
    echo "helper"
    return 0
  fi
  return 1
}

for op in "${OPERATORS[@]}"; do
  CONTROLLER_DIR="operators/${op}/internal/controller"
  INSTRUMENTATION="${CONTROLLER_DIR}/instrumentation.go"

  hdr "Operator: ${op}"

  # Per-operator doc corpus.
  DOC_FILES=()
  if [[ -d "docs/reference/${op}" ]]; then
    for d in "docs/reference/${op}"/*.md; do
      [[ -f "${d}" ]] && DOC_FILES+=("${d}")
    done
  fi

  # Build the union of condition types declared in the map (right-hand side).
  # Either side may be empty — keystone mixes literals and constants, c5c3
  # uses constants exclusively.
  map_lits=$(grep -oE '"[A-Z][A-Za-z]+Ready"' "${INSTRUMENTATION}" | tr -d '"' | sort -u || true)
  map_consts=$(grep -oE 'conditionType[A-Z][A-Za-z]+Ready' "${INSTRUMENTATION}" | sort -u || true)

  if [[ -n "${map_lits}" ]]; then
    info "literal condition types in ${op} instrumentation map:"
    echo "${map_lits}" | sed 's/^/[INFO]   /'
  fi
  if [[ -n "${map_consts}" ]]; then
    info "const-ref condition types in ${op} instrumentation map:"
    echo "${map_consts}" | sed 's/^/[INFO]   /'
  fi

  # Resolved string set (literals plus resolved constants).
  resolved_set="${map_lits}"
  while IFS= read -r c; do
    [[ -z "${c}" ]] && continue
    v=$(resolve_const "${CONTROLLER_DIR}" "${c}")
    if [[ -n "${v}" ]]; then
      resolved_set="${resolved_set}"$'\n'"${v}"
    else
      info "could not resolve const ${c} to a literal — confirm by hand"
    fi
  done <<< "${map_consts}"
  resolved_set=$(echo "${resolved_set}" | sort -u)

  # -------------------------------------------------------------------------
  # K1 — every condition type set in reconcile_*.go is in the map (resolved).
  # Covers literal Type: "<X>Ready" and Type: conditionType<X>Ready call
  # sites. The bare aggregate "Ready" is exempt: it is the top-level roll-up
  # condition, not a sub-reconciler condition (the drift-guard test comment
  # documents that aggregated conditions carry no map entry).
  # -------------------------------------------------------------------------
  hdr "K1 (${op}): every condition type set in reconcile_*.go is registered"
  # Production sub-reconciler sources only. A reconcile_*_test.go builds CR
  # fixtures whose Type: fields name conditions of OTHER kinds — the
  # KeystoneIdentityBackend child's DomainReady, say — which this CR's
  # sub-reconciler instrumentation map is not meant to carry.
  RECONCILE_SRCS=()
  for f in "${CONTROLLER_DIR}"/reconcile_*.go; do
    [[ -f "${f}" ]] || continue
    case "${f}" in
      *_test.go) continue ;;
    esac
    RECONCILE_SRCS+=("${f}")
  done
  callsite_lits=$(grep -hE 'Type:[[:space:]]+"[A-Z][A-Za-z]+Ready"' ${RECONCILE_SRCS[@]+"${RECONCILE_SRCS[@]}"} 2>/dev/null \
    | grep -oE '"[A-Z][A-Za-z]+Ready"' | tr -d '"' | sort -u || true)
  for t in ${callsite_lits}; do
    if grep -qx "${t}" <<<"${resolved_set}"; then
      pass "callsite literal ${t} is registered in instrumentation map"
    else
      fail "callsite literal ${t} is NOT in ${op} instrumentation map — Prometheus condition_type will resolve to UNKNOWN"
    fi
  done
  callsite_consts=$(grep -hE 'Type:[[:space:]]+conditionType[A-Z][A-Za-z]+Ready' ${RECONCILE_SRCS[@]+"${RECONCILE_SRCS[@]}"} 2>/dev/null \
    | grep -oE 'conditionType[A-Z][A-Za-z]+Ready' | sort -u || true)
  for c in ${callsite_consts}; do
    v=$(resolve_const "${CONTROLLER_DIR}" "${c}")
    if [[ -z "${v}" ]]; then
      info "callsite const ${c} could not be resolved to a literal — confirm by hand"
    elif [[ "${v}" == "Ready" ]]; then
      info "callsite const ${c} resolves to the aggregate \"Ready\" — exempt from the map"
    elif grep -qx "${v}" <<<"${resolved_set}"; then
      pass "callsite const ${c} (\"${v}\") is registered in instrumentation map"
    else
      fail "callsite const ${c} (\"${v}\") is NOT in ${op} instrumentation map — Prometheus condition_type will resolve to UNKNOWN"
    fi
  done
  if [[ -z "${callsite_lits}" && -z "${callsite_consts}" ]]; then
    info "no condition-type call sites found in ${#RECONCILE_SRCS[@]} non-test ${CONTROLLER_DIR}/reconcile_*.go file(s)"
  fi

  # -------------------------------------------------------------------------
  # K2 — every conditionType<X>Ready constant is defined exactly once and used
  # -------------------------------------------------------------------------
  hdr "K2 (${op}): every conditionType<X>Ready constant is defined once and used"
  all_const_refs=$(grep -hrEo 'conditionType[A-Z][A-Za-z]+Ready' "${CONTROLLER_DIR}"/*.go 2>/dev/null \
    | sort -u || true)
  for c in ${all_const_refs}; do
    defs=$(grep -hcE "^[[:space:]]*(const[[:space:]]+)?${c}[[:space:]]*=" "${CONTROLLER_DIR}"/*.go 2>/dev/null \
      | awk -F: '{s+=$1} END {print s+0}' || true)
    uses=$(grep -hcE "\\b${c}\\b" "${CONTROLLER_DIR}"/*.go 2>/dev/null \
      | awk -F: '{s+=$1} END {print s+0}')
    if [[ "${defs}" -eq 0 ]]; then
      fail "const ${c} referenced but never defined"
    elif [[ "${defs}" -gt 1 ]]; then
      fail "const ${c} defined ${defs} times — must be unique"
    elif [[ "${uses}" -le 1 ]]; then
      info "const ${c} defined but referenced only ${uses} time(s) — potential dead code"
    else
      pass "const ${c} defined once, referenced ${uses} times"
    fi
  done

  # -------------------------------------------------------------------------
  # K3 — every reconcile_*.go has a paired _test.go
  # -------------------------------------------------------------------------
  hdr "K3 (${op}): every reconcile_*.go has a paired _test.go"
  for f in "${CONTROLLER_DIR}"/reconcile_*.go; do
    [[ -f "${f}" ]] || continue
    case "${f}" in
      *_test.go) continue ;;
    esac
    paired="${f%.go}_test.go"
    if [[ -f "${paired}" ]]; then
      pass "$(basename "${f}") has paired test $(basename "${paired}")"
    else
      fail "${op}: $(basename "${f}") has no paired test (expected $(basename "${paired}"))"
    fi
  done

  # -------------------------------------------------------------------------
  # K4 — every condition type in the map is mentioned in the doc corpus
  # -------------------------------------------------------------------------
  hdr "K4 (${op}): every condition type in the map is documented"
  if [[ ${#DOC_FILES[@]} -gt 0 ]]; then
    info "doc corpus: ${DOC_FILES[*]}"
    while IFS= read -r t; do
      [[ -z "${t}" ]] && continue
      if grep -q "${t}" "${DOC_FILES[@]}"; then
        pass "${t} documented"
      else
        fail "${op}: ${t} set in code but absent from docs/reference/${op}/"
      fi
    done <<< "${resolved_set}"
  else
    info "no reference docs for ${op} (docs/reference/${op}/ missing) — skipping K4"
  fi

  # -------------------------------------------------------------------------
  # K5 — every condition type referenced in the doc corpus is set in code
  # -------------------------------------------------------------------------
  hdr "K5 (${op}): every condition type referenced in docs is set in code"
  if [[ ${#DOC_FILES[@]} -gt 0 ]]; then
    doc_types=$(grep -hoE '\b[A-Z][A-Za-z]+Ready\b' "${DOC_FILES[@]}" 2>/dev/null | sort -u || true)
    for t in ${doc_types}; do
      if grep -qx "${t}" <<<"${resolved_set}"; then
        pass "${t} (doc) is set somewhere in ${op} code"
      else
        # Could be set via a constant we did not resolve, set by another
        # operator (cross-references are legitimate in prose), an ASCII-art
        # abbreviation of a real type (diagrams truncate long names), or stale.
        stem="${t%Ready}"
        if grep -rqE "\"${t}\"|conditionType${t}\b|\b${t}\b" "${CONTROLLER_DIR}"; then
          info "${t} (doc) appears in ${op} code but not via the instrumentation map — confirm by hand"
        elif grep -qE "^${stem}[A-Za-z]+Ready$" <<<"${resolved_set}"; then
          full=$(echo "${resolved_set}" | grep -E "^${stem}[A-Za-z]+Ready$" | sed -n 1p)
          info "${t} (doc) looks like a diagram abbreviation of ${full} — confirm by hand"
        elif grep -rqE "\"${t}\"" operators/*/internal/controller/ operators/*/api/ 2>/dev/null; then
          info "${t} (doc) is set by another operator — cross-reference, confirm by hand"
        elif token_kind=$(classify_non_condition "${t}"); then
          case "${token_kind}" in
            reason) info "${t} (doc) is a condition *reason*, not a condition type — it belongs in the Reason column" ;;
            helper) info "${t} (doc) is a Go helper function name, not a condition type" ;;
          esac
        else
          fail "${op}: ${t} (doc) is not set anywhere in code — stale documentation?"
        fi
      fi
    done
  else
    info "no reference docs for ${op} — skipping K5"
  fi

  # -------------------------------------------------------------------------
  # Inventory — per-reconciler condition types and tests
  # -------------------------------------------------------------------------
  hdr "Inventory (${op}) — sub-reconcilers and the condition types they set"
  for f in "${CONTROLLER_DIR}"/reconcile_*.go; do
    [[ -f "${f}" ]] || continue
    case "${f}" in
      *_test.go) continue ;;
    esac
    fname=$(basename "${f}")
    lits=$( { grep -oE 'Type:[[:space:]]+"[A-Z][A-Za-z]+Ready"' "${f}" 2>/dev/null || true; } \
      | grep -oE '"[A-Z][A-Za-z]+Ready"' | tr -d '"' | sort -u | tr '\n' ',' | sed 's/,$//' || true)
    cnst=$( { grep -oE 'Type:[[:space:]]+conditionType[A-Z][A-Za-z]+Ready' "${f}" 2>/dev/null || true; } \
      | grep -oE 'conditionType[A-Z][A-Za-z]+Ready' | sort -u | tr '\n' ',' | sed 's/,$//' || true)
    info "${fname}: literals=[${lits}] consts=[${cnst}]"
  done
done

# ---------------------------------------------------------------------------
# K6 — the cross-operator target-clusters page references only conditions
#      some operator actually sets
# ---------------------------------------------------------------------------
# docs/reference/target-clusters.md documents the placement contract across
# every operator (gate conditions with TargetClusterUnavailable, KORCReady
# wait states, satellite-CRD conditions). It lives outside every per-operator
# doc corpus, so K4/K5 never read it — a condition renamed in code would go
# stale there unnoticed without this check.
hdr "K6: docs/reference/target-clusters.md condition references resolve"
TC_DOC="docs/reference/target-clusters.md"
if [[ -f "${TC_DOC}" ]]; then
  tc_types=$(grep -hoE '\b[A-Z][A-Za-z]+Ready\b' "${TC_DOC}" 2>/dev/null | sort -u || true)
  for t in ${tc_types}; do
    if grep -rqE "\"${t}\"|conditionType${t}\b" operators/*/internal/controller/ internal/common/ 2>/dev/null; then
      pass "${t} (target-clusters.md) is set by some operator"
    elif token_kind=$(classify_non_condition "${t}"); then
      case "${token_kind}" in
        reason) info "${t} (target-clusters.md) is a condition *reason*, not a condition type" ;;
        helper) info "${t} (target-clusters.md) is a Go helper function name, not a condition type" ;;
      esac
    else
      fail "target-clusters.md references ${t}, which no operator sets — stale cross-cluster doc?"
    fi
  done
else
  info "docs/reference/target-clusters.md missing — skipping K6"
fi

# ---------------------------------------------------------------------------
hdr "Summary"
if [[ ${FAIL_COUNT} -eq 0 ]]; then
  echo "[PASS] no condition-coverage findings"
  exit 0
else
  echo "[FAIL] ${FAIL_COUNT} condition-coverage finding(s)"
  exit 1
fi
