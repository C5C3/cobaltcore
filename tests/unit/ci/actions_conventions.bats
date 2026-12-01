#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the conventions every composite action under .github/actions/ and
# every workflow under .github/workflows/ follows: the SPDX header, an explicit
# shell on every composite run: step, the sbom input checks of
# supply-chain-attest, a SHA pin on every external uses: reference, no token
# persisted by actions/checkout, no ${{ }} expansion inside a run: script, and
# no write scope in the top-level permissions of a workflow.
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
# command that needs it. GitHub substitutes a ${{ }} expansion into a run:
# script before the shell parses it, so a value that holds shell syntax runs as
# code; a step passes the value through its env: instead, and the script reads
# the variable. A top-level write scope reaches every job of the workflow; the
# job that writes declares it, and a workflow_call workflow, whose top-level
# block is what its caller grants, is exempt. Every external action in use is
# named in the allow list of docs/reference/ci-cd/ci-security.md, which the
# repository's Actions permissions are set to, so a new one fails here before
# it fails at the set-up of a job. .github/CODEOWNERS assigns the
# workflows, the scripts they run and the build inputs to the code owner.
# docs/reference/ci-cd/ci-security.md describes these conventions.
#
# Usage: bin/bats tests/unit/ci/actions_conventions.bats

load '../../lib/bats/common'

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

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

# top_level_writes <file>...
# Echoes every write scope the top-level permissions: block of a workflow
# grants, and a write-all block, unless the workflow is triggered by
# workflow_call alone: such a workflow declares there what its caller grants.
top_level_writes() {
  local f triggers
  for f in "$@"; do
    triggers="$(workflow_triggers "$f")"
    [ "$triggers" != workflow_call ] || continue
    awk -v f="$(rel "$f")" '
      /^permissions:/ {
        in_p = 1
        if ($0 ~ /write-all/) print f ": top-level permissions are write-all"
        next
      }
      in_p && /^[^ #]/ { exit }
      in_p && /^[[:space:]]*#/ { next }
      in_p && /:[[:space:]]*write/ {
        line = $0
        sub(/^[[:space:]]*/, "", line)
        sub(/[[:space:]]*#.*/, "", line)
        print f ": top-level permissions grant " line
      }
    ' "$f"
  done
}

# The paths whose changes need the review of the code owner, and the owner.
CODEOWNED_PATHS="/.github/ /Makefile /hack/ /scripts/ /flake.nix /flake.lock /nix/ /renovate.json"
CODE_OWNER="@berendt"

# codeowner_problems <CODEOWNERS file>
# Echoes every path of CODEOWNED_PATHS that no line of the file assigns to
# CODE_OWNER alone.
codeowner_problems() {
  local path line
  for path in $CODEOWNED_PATHS; do
    line="$(awk -v p="$path" '$1 == p' "$1" 2>/dev/null)"
    if [ -z "$line" ]; then
      printf '%s: no line for %s\n' "$(rel "$1")" "$path"
    elif [ "$(awk '{ print NF }' <<<"$line")" != 2 ] || [ "$(awk '{ print $2 }' <<<"$line")" != "$CODE_OWNER" ]; then
      printf '%s: %s is not owned by %s alone: %s\n' "$(rel "$1")" "$path" "$CODE_OWNER" "$line"
    fi
  done
}

# The page that carries selected-actions.json, the allow list the
# repository's Actions permissions are set to.
SECURITY_PAGE="$PROJECT_ROOT/docs/reference/ci-cd/ci-security.md"

# external_actions <file>...
# Echoes every external action the files use, without its ref, once each:
# no local ./ action, no docker:// image, and none that GitHub owns
# (actions/*, github/*), which github_owned_allowed covers.
external_actions() {
  grep -hE '^[[:space:]]*(- )?uses:[[:space:]]' "$@" |
    sed -E 's/^[[:space:]]*(- )?uses:[[:space:]]*//; s/@.*//' |
    grep -vE '^(\./|docker://|actions/|github/)' | LC_ALL=C sort -u
}

# unlisted_actions <page> <file>...
# Echoes every external action the files use that the page does not name as
# "<action>@*", the form of patterns_allowed.
unlisted_actions() {
  local page="$1" action
  shift
  for action in $(external_actions "$@"); do
    grep -qF "\"${action}@*\"" "$page" ||
      printf '%s: %s is in use but not in patterns_allowed\n' "$(rel "$page")" "$action"
  done
}

# templated_runs <file>...
# Echoes every run: step whose script holds a ${{ }} expansion.
templated_runs() {
  local f
  for f in "$@"; do
    step_report "$f" '(.value.run // "") | contains("${{")' 'run: script expands ${{ }}'
  done
}

# job_matrix_env <file>...
# Echoes every MATRIX_* variable a job declares in its own env:, where every
# step and action of the job sees it, instead of in the env: of the step that
# reads it.
job_matrix_env() {
  local f
  for f in "$@"; do
    yq -r '.jobs // {} | to_entries | .[] | .key as $job | .value.env // {} | keys | .[] | select(test("^MATRIX_")) | "job " + $job + " declares " + . + " in its env:"' "$f" |
      while IFS= read -r line; do
        printf '%s: %s\n' "$(rel "$f")" "$line"
      done
  done
}

# undeclared_matrix_vars <file>...
# Echoes every MATRIX_* variable a run: script reads, as $MATRIX_X or
# ${MATRIX_X}, that the env: of its own step does not declare: the script
# would read an empty string.
undeclared_matrix_vars() {
  local f job idx vars name v tab
  tab="$(printf '\t')"
  for f in "$@"; do
    yq -r "$STEPS_QUERY | select(.value.run) | ((.value.env // {}) | keys) as \$keys | (([.value.run | match(\"[\$][{]?MATRIX_[A-Z0-9_]+\"; \"g\") | .string | sub(\"^[\$][{]?\"; \"\")] | unique) - \$keys) as \$missing | select(\$missing | length > 0) | .job + \"$tab\" + (.key + 1 | tostring) + \"$tab\" + (\$missing | join(\" \")) + \"$tab\" + (.value.name // \"\")" "$f" |
      while IFS="$tab" read -r job idx vars name; do
        [ -n "$job" ] || continue
        for v in $vars; do
          printf '%s: job %s, step %s%s: reads %s, which the step'"'"'s env: does not declare\n' \
            "$(rel "$f")" "$job" "$idx" "${name:+ ($name)}" "$v"
        done
      done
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

@test "every MATRIX_ variable sits in the env: of the step that reads it" {
  require_mikefarah_yq
  run job_matrix_env ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}
  assert_eq "no job declares a MATRIX_ variable in its env:" "" "$output"
  assert_eq "the check exits 0" 0 "$status"

  local reads
  reads="$(cat ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"} |
    grep -oE '\$\{?MATRIX_[A-Z0-9_]+' | grep -c . || true)"
  assert_gte "the workflows and actions read a MATRIX_ variable at least 114 times" "$reads" 114

  run undeclared_matrix_vars ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}
  assert_eq "every step declares the MATRIX_ variables its script reads" "" "$output"
  assert_eq "the undeclared check exits 0" 0 "$status"
}

@test "a MATRIX_ variable the reading step does not declare is reported" {
  require_mikefarah_yq
  local wf="$BATS_TEST_TMPDIR/workflow.yaml"
  cat >"$wf" <<'EOF'
jobs:
  tempest:
    env:
      MATRIX_RELEASE: ${{ matrix.release }}
    steps:
      - name: Load images
        env:
          MATRIX_CONFIG_DIR: ${{ matrix.config-dir }}
        run: |
          kubectl apply -f "${MATRIX_CONFIG_DIR}/01-catalog-setup-job.yaml"
          echo "${MATRIX_RELEASE}"
      - env:
          MATRIX_OPERATOR: ${{ matrix.operator }}
        run: echo "${MATRIX_OPERATOR}"
      - run: make test OPERATOR="$MATRIX_OPERATOR"
EOF
  run undeclared_matrix_vars "$wf"
  assert_eq "the job-level entry and the other step's entry do not count" \
    "$(rel "$wf"): job tempest, step 1 (Load images): reads MATRIX_RELEASE, which the step's env: does not declare
$(rel "$wf"): job tempest, step 3: reads MATRIX_OPERATOR, which the step's env: does not declare" "$output"
}

@test "a MATRIX_ variable in the env: of a job is reported" {
  require_mikefarah_yq
  local wf="$BATS_TEST_TMPDIR/workflow.yaml"
  cat >"$wf" <<'EOF'
jobs:
  tempest:
    env:
      E2E_COVERAGE: "true"
      MATRIX_RELEASE: ${{ matrix.release }}
    steps:
      - name: Load images
        env:
          MATRIX_CONFIG_DIR: ${{ matrix.config-dir }}
        run: echo "${MATRIX_RELEASE}" "${MATRIX_CONFIG_DIR}"
  lint:
    steps:
      - run: make lint
EOF
  run job_matrix_env "$wf"
  assert_eq "the job entry is named, the step entry is not" \
    "$(rel "$wf"): job tempest declares MATRIX_RELEASE in its env:" "$output"
}

@test "no run: script of a workflow or an action expands \${{ }}" {
  require_mikefarah_yq
  local runs
  runs="$(cat ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"} |
    grep -cE '^[[:space:]]*(- )?run:' || true)"
  assert_gte "the workflows and actions hold run: steps" "$runs" 1

  run templated_runs ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}
  assert_eq "no run: script expands a template" "" "$output"
  assert_eq "the check exits 0" 0 "$status"
}

@test "a run: script that expands \${{ }} is reported with its file and step" {
  require_mikefarah_yq
  local wf="$BATS_TEST_TMPDIR/workflow.yaml" action="$BATS_TEST_TMPDIR/action.yaml"
  cat >"$wf" <<'EOF'
jobs:
  build:
    steps:
      - name: Print the commit
        run: echo ${{ github.sha }}
      - name: Print it from the env
        env:
          SHA: ${{ github.sha }}
        run: echo "${SHA}"
  test:
    steps:
      - run: |
          echo start
          make test OPERATOR="${{ matrix.target }}"
EOF
  cat >"$action" <<'EOF'
runs:
  using: composite
  steps:
    - shell: bash
      env:
        PLATFORM: ${{ inputs.platform }}
      run: echo "${PLATFORM}"
EOF
  run templated_runs "$wf" "$action"
  assert_eq "the two steps with a template in their script are named, nothing else" \
    "$(rel "$wf"): job build, step 1 (Print the commit): run: script expands \${{ }}
$(rel "$wf"): job test, step 1: run: script expands \${{ }}" "$output"
}

@test "no workflow grants a write scope at its top level" {
  run top_level_writes ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}
  assert_eq "no top-level write scope" "" "$output"
  assert_eq "the check exits 0" 0 "$status"

  # The exemption is in use: without it the check would name this file.
  assert_file_contains_fixed "ci-build-e2e-images.yaml declares packages: write at its top level" \
    "$PROJECT_ROOT/.github/workflows/ci-build-e2e-images.yaml" "  packages: write"
}

@test "a top-level write scope or write-all is reported, a workflow_call one is not" {
  local docs="$BATS_TEST_TMPDIR/deploy-docs.yaml" all="$BATS_TEST_TMPDIR/all.yaml"
  awk '{ print } /^  contents: read$/ && !done { print "  pages: write # Pages"; done = 1 }' \
    "$PROJECT_ROOT/.github/workflows/deploy-docs.yaml" >"$docs"
  if cmp -s "$PROJECT_ROOT/.github/workflows/deploy-docs.yaml" "$docs"; then
    fail "the fixture did not gain a top-level write scope"
  fi
  printf '"on":\n  push:\npermissions: write-all\njobs: {}\n' >"$all"

  run top_level_writes "$docs" "$all" "$PROJECT_ROOT/.github/workflows/ci-build-e2e-images.yaml"
  assert_eq "the two workflows are named with what they grant" \
    "$(rel "$docs"): top-level permissions grant pages: write
$(rel "$all"): top-level permissions are write-all" "$output"
}

@test "CODEOWNERS assigns the CI and the build inputs to the code owner" {
  run codeowner_problems "$PROJECT_ROOT/.github/CODEOWNERS"
  assert_eq "every path has a line with the code owner alone" "" "$output"
  assert_file_contains_fixed "CODEOWNERS carries the SPDX header" \
    "$PROJECT_ROOT/.github/CODEOWNERS" "SPDX-License-Identifier: Apache-2.0"
}

@test "a missing path or a second owner in CODEOWNERS is reported" {
  local copy="$BATS_TEST_TMPDIR/CODEOWNERS"
  grep -v '^/hack/ ' "$PROJECT_ROOT/.github/CODEOWNERS" |
    sed 's|^/nix/ @berendt$|/nix/ @berendt @second-owner|' >"$copy"
  run codeowner_problems "$copy"
  assert_eq "the removed path and the shared one are named" \
    "$(rel "$copy"): no line for /hack/
$(rel "$copy"): /nix/ is not owned by @berendt alone: /nix/ @berendt @second-owner" "$output"

  run codeowner_problems "$BATS_TEST_TMPDIR/missing"
  assert_contains "a missing file names every path" "$output" "no line for /renovate.json"
}

@test "the allow list of the security page names every external action in use" {
  local actions
  actions="$(external_actions ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"})"
  assert_gte "the workflows and actions use at least 15 external actions" \
    "$(grep -c . <<<"$actions")" 15
  assert_contains "a sub-path action keeps its path" "$actions" "fluxcd/flux2/action"

  run unlisted_actions "$SECURITY_PAGE" ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} \
    ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}
  assert_eq "every external action is on the page" "" "$output"
}

@test "an external action missing from the allow list is reported" {
  local page="$BATS_TEST_TMPDIR/ci-security.md"
  grep -vF '"helm/kind-action@*"' "$SECURITY_PAGE" >"$page"
  if cmp -s "$SECURITY_PAGE" "$page"; then
    fail "the page copy still names helm/kind-action"
  fi
  run unlisted_actions "$page" ${ACTION_FILES[@]+"${ACTION_FILES[@]}"} \
    ${WORKFLOW_FILES[@]+"${WORKFLOW_FILES[@]}"}
  assert_eq "the action is named" \
    "$(rel "$page"): helm/kind-action is in use but not in patterns_allowed" "$output"
}
