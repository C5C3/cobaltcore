#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the conventions every composite action under .github/actions/ and
# every workflow under .github/workflows/ follows: the SPDX header, an explicit
# shell on every composite run: step, the sbom input checks of
# supply-chain-attest, a SHA pin on every external uses: reference, and no
# token persisted by actions/checkout.
#
# None of these is checked anywhere else. actionlint lints the workflows only,
# and checks no pins. The runner rejects a composite run: step without shell:
# only when it loads the action, so a rarely used action breaks the first job
# that uses it. A uses: reference by tag runs whatever the tag points to
# on the day of the run: a retargeted tag is a supply-chain change no review
# saw. Renovate's github-actions manager moves an @<sha> # vX.Y.Z pin and its
# comment together, so the pinned form costs no manual bumps. A docker://
# reference is pinned by its image digest instead. A checkout that keeps its
# token writes it into the git configuration of the workspace, where every
# later step and every script the job runs can read it; no workflow runs a git
# command that needs it. docs/reference/ci-cd/ci-security.md describes these
# conventions.
#
# Usage: bin/bats tests/unit/ci/actions_conventions.bats

load '../../lib/bats/common'

shopt -s nullglob
# GitHub loads action.yml as well as action.yaml, and runs workflows under
# either extension, so a file with the other one must not skip the checks.
# The actions the E2E workflows share for their steps sit one level deeper,
# under .github/actions/tests/.
ACTION_FILES=("$PROJECT_ROOT"/.github/actions/*/action.yaml
  "$PROJECT_ROOT"/.github/actions/*/action.yml
  "$PROJECT_ROOT"/.github/actions/*/*/action.yaml
  "$PROJECT_ROOT"/.github/actions/*/*/action.yml)
WORKFLOW_FILES=("$PROJECT_ROOT"/.github/workflows/*.yaml
  "$PROJECT_ROOT"/.github/workflows/*.yml)
shopt -u nullglob

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# Echo the path relative to the repository root.
rel() {
  printf '%s\n' "${1#"$PROJECT_ROOT/"}"
}

# The steps of a workflow or a composite action, as
# "<job> <tab> <index> <tab> <name>" before the filter that follows: a
# workflow's under .jobs, a composite action's under .runs as the job "runs".
STEPS_QUERY='((.jobs // {} | to_entries | .[] | .key as $job | (.value.steps // []) | to_entries | .[] | .job = $job), (.runs.steps // [] | to_entries | .[] | .job = "runs"))'

# step_report <file> <yq filter of a step> <message>
# Echoes "<file>: job <job>, step <n> (<name>): <message>" for every step of
# the workflow or action that the filter selects, n counting from 1.
step_report() {
  local f="$1" job idx name tab
  tab="$(printf '\t')"
  # A string, not an array: yq prints an array literal even for a document
  # whose steps the filter all left out. The tab is literal, since yq before
  # 4.49 prints the escape "\t" as it is.
  yq -r "$STEPS_QUERY | select($2) | .job + \"$tab\" + (.key + 1 | tostring) + \"$tab\" + (.value.name // \"\")" "$f" |
    while IFS="$tab" read -r job idx name; do
      [ -n "$job" ] || continue
      printf '%s: job %s, step %s%s: %s\n' "$(rel "$f")" "$job" "$idx" "${name:+ ($name)}" "$3"
    done
}

# unpersisted_checkouts <file>...
# Echoes every actions/checkout step that does not set
# persist-credentials: false.
unpersisted_checkouts() {
  local f
  for f in "$@"; do
    step_report "$f" \
      '(.value.uses // "" | test("^actions/checkout@")) and .value.with["persist-credentials"] != false' \
      'actions/checkout without persist-credentials: false'
  done
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "the composite actions and the workflows are found" {
  # An empty set would let every test below pass on nothing.
  if [ "${#ACTION_FILES[@]}" -eq 0 ]; then
    fail "no .github/actions/**/action.y[a]ml found"
  else
    check_passed "${#ACTION_FILES[@]} composite actions found"
  fi
  if [ "${#WORKFLOW_FILES[@]}" -eq 0 ]; then
    fail "no .github/workflows/*.y[a]ml found"
  else
    check_passed "${#WORKFLOW_FILES[@]} workflows found"
  fi
}

@test "every action and workflow carries the SPDX header" {
  local f head5
  for f in ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} \
    ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}; do
    head5=$(head -5 "$f")
    soft assert_contains "$(rel "$f") carries SPDX-FileCopyrightText" "$head5" \
      "SPDX-FileCopyrightText"
    soft assert_contains "$(rel "$f") carries SPDX-License-Identifier" "$head5" \
      "SPDX-License-Identifier"
  done
}

@test "every run: step of a composite action names shell: bash" {
  local f run_count shell_count
  for f in ${ACTION_FILES[@]+"${ACTION_FILES[@]}"}; do
    run_count=$(grep -cE '^[[:space:]]+(-[[:space:]]+)?run:([[:space:]]|$)' "$f" || true)
    shell_count=$(grep -cE '^[[:space:]]+(-[[:space:]]+)?shell:[[:space:]]+bash' "$f" || true)
    if [ "$run_count" -eq 0 ]; then
      # An action without run: steps has no shell: to name.
      continue
    fi
    soft assert_eq "$(rel "$f") run: steps all name shell: bash" \
      "$run_count" "$shell_count"
  done
}

@test "supply-chain-attest rejects an sbom scan without its inputs" {
  local action="$PROJECT_ROOT/.github/actions/supply-chain-attest/action.yaml"
  assert_file_contains_fixed "a missing image-digest is rejected" "$action" \
    "image-digest is required when scan-mode=sbom"
  assert_file_contains_fixed "a missing sbom-output-file is rejected" "$action" \
    "sbom-output-file is required when scan-mode=sbom"
}

@test "every external uses: reference is pinned to a SHA or a digest" {
  local f line n value external misses
  for f in ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} \
    ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}; do
    external=0
    misses=0
    while IFS= read -r line; do
      [[ "$line" =~ ^([0-9]+):[[:space:]]*(-[[:space:]]+)?uses:[[:space:]]*(.*)$ ]] ||
        continue
      n=${BASH_REMATCH[1]}
      value=${BASH_REMATCH[3]}
      case "$value" in
        ./*) continue ;;
      esac
      external=$((external + 1))
      if [[ "$value" =~ @[a-f0-9]{40}\ \#\ v ]]; then
        continue
      fi
      if [[ "$value" == docker://* && "$value" =~ @sha256:[a-f0-9]{64}$ ]]; then
        continue
      fi
      soft fail "$(rel "$f"):$n is not SHA-pinned: $value"
      misses=$((misses + 1))
    done <<<"$(grep -nE '^[[:space:]]*(- )?uses:[[:space:]]' "$f")"

    if [ "$external" -eq 0 ]; then
      # A file without external uses: references has nothing to pin.
      continue
    elif [ "$misses" -eq 0 ]; then
      check_passed "$(rel "$f"): $external external uses: references are SHA-pinned"
    fi
  done
}

@test "every actions/checkout step sets persist-credentials: false" {
  require_mikefarah_yq
  local found
  found="$(cat ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"} |
    grep -cE '^[[:space:]]*(- )?uses: actions/checkout@' || true)"
  assert_gte "the workflows and actions hold at least 84 checkouts" "$found" 84

  run unpersisted_checkouts ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} \
    ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}
  assert_eq "no checkout keeps its token" "" "$output"
  assert_eq "the check exits 0" 0 "$status"
}

@test "a checkout that keeps its token is reported, with a with: block and without" {
  require_mikefarah_yq
  local wf="$BATS_TEST_TMPDIR/workflow.yaml" action="$BATS_TEST_TMPDIR/action.yaml"
  cat >"$wf" <<'EOF'
jobs:
  build:
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7
      - name: Check out with history
        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7
        with:
          fetch-depth: 0
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7
        with:
          persist-credentials: false
EOF
  cat >"$action" <<'EOF'
runs:
  using: composite
  steps:
    - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7
      with:
        persist-credentials: true
EOF
  run unpersisted_checkouts "$wf" "$action"
  assert_eq "the two workflow steps and the action step are named" \
    "$(rel "$wf"): job build, step 1: actions/checkout without persist-credentials: false
$(rel "$wf"): job build, step 2 (Check out with history): actions/checkout without persist-credentials: false
$(rel "$action"): job runs, step 1: actions/checkout without persist-credentials: false" "$output"
}
