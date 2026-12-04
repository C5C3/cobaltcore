#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that publishing and the binary cache token stay on the protected
# refs:
#   - every cachix-auth-token: line under .github/workflows/ passes
#     CACHIX_AUTH_TOKEN on a push or dispatch run of main or a stable/ branch
#     and the empty string everywhere else, and secrets.CACHIX_AUTH_TOKEN
#     appears in no other form under .github/;
#   - in build-images.yaml every job that holds id-token: write and skips a
#     pull request in its own if: also requires main or a stable/ branch,
#     and the changes job, which every image job needs, skips a dispatch on
#     any other ref;
#   - development images publish on main. Component and distribution
#     publishing require a release branch dispatch with a version;
#   - release jobs and their local actions restore no Actions cache.
#
# Each check fails on a tree without anything to check, which would
# otherwise pass on nothing. docs/reference/ci-cd/ci-security.md describes
# the trust model.
#
# Usage: bin/bats tests/unit/ci/publish_refs.bats

load '../../lib/bats/common'

# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

GITHUB_DIR="$PROJECT_ROOT/.github"
BUILD_IMAGES="$GITHUB_DIR/workflows/build-images.yaml"
# shellcheck disable=SC2034 # read by tests/lib/ci_yaml.sh
CI_YAML="$GITHUB_DIR/workflows/ci.yaml"
REF_CLAUSE="(github.ref == 'refs/heads/main' || startsWith(github.ref, 'refs/heads/stable/'))"
CHANGES_IF="github.event_name != 'workflow_dispatch' || github.ref == 'refs/heads/main' || startsWith(github.ref, 'refs/heads/stable/')"
MERGE_JOBS="merge-backup-shifter-image merge-hvo-image merge-keystone-federation-proxy-image merge-kna-image merge-libvirt-image merge-nova-compute-image merge-ovn-image merge-service-images merge-tempest-image"
COMPONENT_WORKFLOW="$GITHUB_DIR/workflows/component-release.yaml"
TOKEN_LITERAL="\${{ github.event_name != 'pull_request' && (github.ref == 'refs/heads/main' || startsWith(github.ref, 'refs/heads/stable/')) && secrets.CACHIX_AUTH_TOKEN || '' }}"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# off_literal_lines <github-dir> <problem>
# Reads "<file>:<line>:<content>" hits of grep -rn on stdin and echoes
# "<file>:<line>: <problem>" for every hit whose content, without its indent,
# is not the cachix-auth-token: line with the ref-scoped literal.
off_literal_lines() {
  local dir="$1" hit file rest n content
  while IFS= read -r hit; do
    [ -n "$hit" ] || continue
    file="${hit%%:*}"
    rest="${hit#*:}"
    n="${rest%%:*}"
    content="${rest#*:}"
    content="${content#"${content%%[! ]*}"}"
    [ "$content" = "cachix-auth-token: $TOKEN_LITERAL" ] ||
      printf '%s:%s: %s\n' "${file#"$dir"/}" "$n" "$2"
  done
}

# check_token_literal <github-dir>
# Echoes "<file>:<line>: <problem>" for every cachix-auth-token: line under
# <github-dir>/workflows/ whose value is not the ref-scoped literal and for
# every line under <github-dir> that names secrets.CACHIX_AUTH_TOKEN off such
# a line, and returns 1 when there is a problem or no such line at all.
check_token_literal() {
  local dir="$1" hits
  hits="$(grep -rnE '^[[:space:]]*cachix-auth-token:' "$dir/workflows" 2>/dev/null || true)"
  {
    [ -n "$hits" ] || printf 'no cachix-auth-token: line found in %s\n' "$dir/workflows"
    off_literal_lines "$dir" 'cachix-auth-token is not the ref-scoped literal' <<<"$hits"
    grep -rnF 'secrets.CACHIX_AUTH_TOKEN' "$dir" 2>/dev/null |
      off_literal_lines "$dir" 'secrets.CACHIX_AUTH_TOKEN outside the ref-scoped literal'
  } | sort -u | grep . && return 1
  return 0
}

# job_if <job body>
# Echoes the job-level if: of the body, a block scalar joined into one line.
job_if() {
  awk '
    /^    if: *[|>]/ { in_if = 1; next }
    /^    if: / { sub(/^    if: */, ""); print; exit }
    in_if && /^      / { sub(/^ */, ""); printf "%s%s", sep, $0; sep = " "; next }
    in_if { exit }
  ' <<<"$1"
}

# signing_jobs <workflow>
# Echoes every job of the workflow that holds id-token: write and whose own
# if: skips a pull request, one per line.
signing_jobs() {
  local CI_YAML="$1" job body
  for job in $(job_names); do
    body="$(job_caller "$job")"
    grep -qE '^      id-token: write' <<<"$body" || continue
    case "$(job_if "$body")" in
      *"github.event_name != 'pull_request'"*) printf '%s\n' "$job" ;;
    esac
  done
}

# check_merge_ref_clause <workflow>
# Echoes every signing job whose if: lacks the ref clause, and returns 1
# when there is one or when the workflow has no signing job.
check_merge_ref_clause() {
  local CI_YAML="$1" jobs job
  jobs="$(signing_jobs "$1")"
  {
    [ -n "$jobs" ] ||
      printf 'no job with id-token: write and a pull_request condition found in %s\n' "${1##*/}"
    for job in $jobs; do
      case "$(job_if "$(job_caller "$job")")" in
        *"$REF_CLAUSE"*) ;;
        *) printf '%s: job %s signs off a pull request, and its if: lacks %s\n' "${1##*/}" "$job" "$REF_CLAUSE" ;;
      esac
    done
  } | grep . && return 1
  return 0
}

# local_actions_of <github-dir> <text>
# Echoes the name of every local action the text uses, and of every local
# action those use in turn, once each.
local_actions_of() {
  local dir="$1" todo next a seen=" "
  todo="$(sed -n 's|^[[:space:]]*\(- \)\{0,1\}uses: \./\.github/actions/\([^ ]*\)$|\2|p' <<<"$2")"
  while [ -n "$todo" ]; do
    next=""
    for a in $todo; do
      case "$seen" in *" $a "*) continue ;; esac
      seen="$seen$a "
      printf '%s\n' "$a"
      next="$next $(sed -n 's|^[[:space:]]*\(- \)\{0,1\}uses: \./\.github/actions/\([^ ]*\)$|\2|p' "$dir/actions/$a/action.yaml")"
    done
    todo="$(printf '%s' "$next" | tr -s ' ')"
    todo="${todo# }"
  done
}

# cache_uses <text>
# Echoes each cache-aware action named below, and each type=gha build cache,
# that the uncommented lines of the text use, once each.
# docker/setup-buildx-action and docker/setup-qemu-action restore a binary or
# an image from the cache by default, so a step of either counts unless its
# with: sets cache-binary: false or cache-image: false.
# GitHub resolves an action's owner and repository in any case, so the names
# match in any case, quoted or not.
cache_uses() {
  {
    grep -v '^[[:space:]]*#' <<<"$1" |
      grep -oiE '(actions/cache(/restore)?|actions/setup-(python|java|dotnet)|astral-sh/setup-uv|golangci/golangci-lint-action|DeterminateSystems/magic-nix-cache-action|nix-community/cache-nix-action|Swatinem/rust-cache)@|type=gha' |
      sed 's/@$//'
    # A step starts at a "-" line no deeper than the dash of the step before,
    # and ends at the next one or at a line no deeper than its dash. Its keys
    # sit in the column of its first key, on the dash line or below a bare
    # dash. An input is a line in the column of the first line under with:,
    # so a line under env: or inside a block scalar turns no cache off.
    awk '
      function flush() {
        if (buildx && !no_binary) print "docker/setup-buildx-action"
        if (qemu && !no_image) print "docker/setup-qemu-action"
        if (setup_go && !no_go_cache) print "actions/setup-go"
        if (setup_node && (!no_node_cache || explicit_node_cache)) print "actions/setup-node"
        setup_go = setup_node = no_go_cache = no_node_cache = explicit_node_cache = 0
        in_step = buildx = qemu = no_binary = no_image = 0
      }
      /^ *#/ || /^ *$/ { next }
      { match($0, /^ */); col = RLENGTH }
      in_step && col <= dash && !/^ *-( |$)/ { flush() }
      /^ *-( |$)/ && (!in_step || col <= dash) {
        flush(); in_step = 1; dash = col; keys = 0
        match($0, /^ *- */); col = RLENGTH
        if (col == length($0)) next
      }
      !in_step { next }
      { l = tolower(substr($0, col + 1)) }
      !keys { keys = col }
      col == keys { in_with = (l ~ /^with: *$/); input = 0 }
      in_with && col > keys && !input { input = col }
      col == keys && l ~ /^uses: *["\047]?actions\/setup-go@/ { setup_go = 1 }
      col == keys && l ~ /^uses: *["\047]?actions\/setup-node@/ { setup_node = 1 }
      in_with && col == input && l ~ /^cache: *["\047]?false["\047]? *$/ { no_go_cache = 1 }
      in_with && col == input && l ~ /^package-manager-cache: *["\047]?false["\047]? *$/ { no_node_cache = 1 }
      in_with && col == input && l ~ /^cache:/ { explicit_node_cache = 1 }
      l ~ /docker\/setup-buildx-action@/ { buildx = 1 }
      l ~ /docker\/setup-qemu-action@/ { qemu = 1 }
      in_with && col == input && l ~ /^cache-binary: *["\047]?false["\047]? *$/ { no_binary = 1 }
      in_with && col == input && l ~ /^cache-image: *["\047]?false["\047]? *$/ { no_image = 1 }
      END { flush() }
    ' <<<"$1"
  } | sort -u
}

# check_publish_no_cache <github-dir>
# Echoes every component or distribution publishing job that uses a
# cache, itself or through a local action, and returns 1 when there is one.
check_publish_no_cache() {
  local dir="$1" job body a hit workflow jobs
  for workflow in ci.yaml component-release.yaml; do
    case "$workflow" in
      ci.yaml) jobs="build-and-push merge-operator-images candidate-state github-release" ;;
      component-release.yaml) jobs="plan build publish" ;;
    esac
    for job in $jobs; do
      body="$(CI_YAML="$dir/workflows/$workflow" job_caller "$job")"
      for hit in $(cache_uses "$body"); do
        printf '%s: job %s uses %s\n' "$workflow" "$job" "$hit"
      done
      for a in $(local_actions_of "$dir" "$body"); do
        for hit in $(cache_uses "$(cat "$dir/actions/$a/action.yaml")"); do
          printf '%s: job %s uses %s through .github/actions/%s\n' "$workflow" "$job" "$hit" "$a"
        done
      done
    done
  done | grep . && return 1
  return 0
}

# copy_github <dir>
# Copies the publishing workflows and every action.yaml into <dir>, the layout of .github/.
# Only YAML is copied, never a script.
copy_github() {
  local f
  mkdir -p "$1/workflows"
  cp "$CI_YAML" "$COMPONENT_WORKFLOW" "$1/workflows/"
  for f in "$GITHUB_DIR"/actions/*/action.yaml "$GITHUB_DIR"/actions/*/*/action.yaml; do
    mkdir -p "$(dirname "$1/${f#"$GITHUB_DIR"/}")"
    cp "$f" "$1/${f#"$GITHUB_DIR"/}"
  done
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "every cachix-auth-token: line passes the token on main and stable/ only" {
  local count
  count="$(grep -rhE '^[[:space:]]*cachix-auth-token:' "$GITHUB_DIR/workflows" | grep -cF "$TOKEN_LITERAL")"
  assert_gte "build-images.yaml and ci.yaml hold at least 12 token lines" "$count" 12

  run check_token_literal "$GITHUB_DIR"
  assert_eq "the check reports no problem on the tree" "" "$output"
  assert_eq "the check exits 0 on the tree" 0 "$status"
}

@test "a token line that passes the secret on every ref fails, naming its file and line" {
  local dir="$BATS_TEST_TMPDIR/github" n
  mkdir -p "$dir/workflows"
  cp "$GITHUB_DIR/workflows/build-images.yaml" "$GITHUB_DIR/workflows/ci.yaml" "$dir/workflows/"
  n="$(grep -nF "cachix-auth-token: $TOKEN_LITERAL" "$dir/workflows/ci.yaml" | head -1 | cut -d: -f1)"
  assert_not_empty "ci.yaml holds a token line" "$n"
  awk -v n="$n" 'NR == n { sub(/cachix-auth-token: .*/, "cachix-auth-token: ${{ secrets.CACHIX_AUTH_TOKEN }}") } { print }' \
    "$GITHUB_DIR/workflows/ci.yaml" >"$dir/workflows/ci.yaml"
  if cmp -s "$GITHUB_DIR/workflows/ci.yaml" "$dir/workflows/ci.yaml"; then
    fail "the fixture still holds the literal on line $n"
  fi

  run check_token_literal "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check names the line twice: the value and the secret" \
    "workflows/ci.yaml:$n: cachix-auth-token is not the ref-scoped literal
workflows/ci.yaml:$n: secrets.CACHIX_AUTH_TOKEN outside the ref-scoped literal" "$output"
}

@test "a secret passed through another key fails" {
  local dir="$BATS_TEST_TMPDIR/github"
  mkdir -p "$dir/workflows"
  cp "$GITHUB_DIR/workflows/ci.yaml" "$dir/workflows/"
  printf '        env:\n          CACHIX_AUTH_TOKEN: ${{ secrets.CACHIX_AUTH_TOKEN }}\n' >>"$dir/workflows/ci.yaml"
  run check_token_literal "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_contains "the check names the env entry" "$output" \
    "secrets.CACHIX_AUTH_TOKEN outside the ref-scoped literal"
}

@test "a directory without a token line fails instead of passing on nothing" {
  local dir="$BATS_TEST_TMPDIR/github"
  mkdir -p "$dir/workflows"
  cp "$GITHUB_DIR/workflows/deploy-docs.yaml" "$dir/workflows/"
  run check_token_literal "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check says so" "no cachix-auth-token: line found in $dir/workflows" "$output"
}

@test "build-images.yaml signs and publishes from main and stable/ branches only" {
  local jobs
  jobs="$(signing_jobs "$BUILD_IMAGES" | sort | tr '\n' ' ')"
  assert_eq "the nine merge jobs are the jobs that sign off a pull request" \
    "$MERGE_JOBS " "$jobs"

  run check_merge_ref_clause "$BUILD_IMAGES"
  assert_eq "the check reports no problem on the tree" "" "$output"
  assert_eq "the check exits 0 on the tree" 0 "$status"

  local CI_YAML="$BUILD_IMAGES"
  assert_eq "changes skips a dispatch on any ref but main and stable/" \
    "$CHANGES_IF" "$(job_if "$(job_caller changes)")"
}

@test "a merge job without the ref clause fails, naming it" {
  local copy="$BATS_TEST_TMPDIR/build-images.yaml"
  awk -v key="  merge-ovn-image:" '
    $0 == key { in_job = 1; print; next }
    in_job && /^  [#a-z0-9-]/ { in_job = 0 }
    in_job && /^    if: / { print "    if: github.event_name != '"'"'pull_request'"'"'"; next }
    { print }
  ' "$BUILD_IMAGES" >"$copy"
  if cmp -s "$BUILD_IMAGES" "$copy"; then
    fail "the fixture still holds the ref clause of merge-ovn-image"
  fi

  run check_merge_ref_clause "$copy"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check names merge-ovn-image alone" \
    "build-images.yaml: job merge-ovn-image signs off a pull request, and its if: lacks $REF_CLAUSE" \
    "$output"
}

@test "a workflow without a signing job fails instead of passing on nothing" {
  local copy="$BATS_TEST_TMPDIR/build-images.yaml"
  grep -v 'id-token: write' "$BUILD_IMAGES" >"$copy"
  run check_merge_ref_clause "$copy"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check says so" \
    "no job with id-token: write and a pull_request condition found in build-images.yaml" "$output"
}

@test "development images publish on main and distributions require a series dispatch" {
  local push
  push="$(awk '
    /^"on":$/ { in_on = 1; next }
    in_on && /^[^ #]/ { exit }
    in_on && /^  push:$/ { in_push = 1; next }
    in_push && /^  [a-z_]/ { exit }
    in_push && /^    [a-z]/ { print }
  ' "$CI_YAML")"
  assert_eq "the push trigger names main and the v* tags, nothing else" \
    'branches: [main]
tags: ["v*"]' "$(sed 's/^ *//' <<<"$push")"

  local job
  for job in build-and-push merge-operator-images; do
    soft assert_contains "$job requires a main push" "$(job_if "$(job_caller "$job")")" \
      "github.event_name == 'push' && github.ref == 'refs/heads/main'"
  done
  local plan publish
  plan="$(job_if "$(job_caller candidate-state)")"
  assert_eq "only a series branch can cut a candidate or stable" \
    "github.repository == 'C5C3/cobaltcore' && github.event_name == 'workflow_dispatch' && startsWith(github.ref, 'refs/heads/release/') && (inputs.distribution == 'candidate' || inputs.distribution == 'stable')" "$plan"
  publish="$(job_caller github-release)"
  assert_contains "publishing waits for preview and components" "$publish" "    needs: [candidate-state, candidate-components]"
  local gate
  gate="$(job_if "$publish")"
  assert_contains "a release requires a version" "$gate" "needs.candidate-state.outputs.version"
  assert_contains "candidate requires verified component publication" "$gate" "inputs.distribution == 'candidate' && needs.candidate-components.result == 'success'"
  assert_contains "stable skips component publication" "$gate" "inputs.distribution == 'stable' && needs.candidate-components.result == 'skipped'"
  assert_eq "only a versioned candidate starts the component workflow" \
    "inputs.distribution == 'candidate' && needs.candidate-state.outputs.version" "$(job_if "$(job_caller candidate-components)")"
  assert_contains "the candidate invokes the component publisher" "$(job_caller candidate-components)" "uses: ./.github/workflows/component-release.yaml"
}

@test "main previews pending versions and only a release series dispatch can publish components" {
  local CI_YAML="$COMPONENT_WORKFLOW"
  assert_eq "main pushes run the pending preview" \
    "github.event_name == 'push' && github.ref == 'refs/heads/main'" "$(job_if "$(job_caller pending)")"
  assert_contains "main uses the read-only component command" "$(job_caller pending)" "components.mjs pending"
  assert_eq "the publishing plan requires an upstream series dispatch" \
    "github.repository == 'C5C3/cobaltcore' && github.event_name == 'workflow_dispatch' && startsWith(github.ref, 'refs/heads/release/')" "$(job_if "$(job_caller plan)")"
  assert_contains "building requires the plan" "$(job_caller build)" "    needs: plan"
  assert_contains "publishing waits for the plan and builds" "$(job_caller publish)" "    needs: [plan, build]"
  assert_contains "publishing requires a successful plan" "$(job_if "$(job_caller publish)")" \
    "needs.plan.result == 'success' && needs.plan.outputs.planned != '[]'"
}

@test "every component sets up Go before installing regctl" {
  local setup install
  setup="$(yq -er '.jobs.publish.steps[] | select(.uses == "actions/setup-go@*" and .if == null) | key' "$COMPONENT_WORKFLOW")"
  install="$(yq -er '.jobs.publish.steps[] | select(.run == "go install */regctl@*" and .if == null) | key' "$COMPONENT_WORKFLOW")"
  (( setup < install ))
}

@test "no publishing job restores a cache" {
  run check_publish_no_cache "$GITHUB_DIR"
  assert_eq "the check reports no problem on the tree" "" "$output"
  assert_eq "the check exits 0 on the tree" 0 "$status"

  local actions
  actions="$(local_actions_of "$GITHUB_DIR" "$(job_caller build-and-push)")"
  assert_contains "the check follows build-and-push into setup-nix" "$actions" "setup-nix"
  assert_contains "the check follows build-nix-image into supply-chain-attest" "$actions" \
    "supply-chain-attest"
}

@test "Go and Node release setup steps require their cache opt-outs" {
  local dir="$BATS_TEST_TMPDIR/github"
  copy_github "$dir"
  sed -e '/^          cache: false$/d' -e 's/package-manager-cache: false/cache: npm/' \
    "$COMPONENT_WORKFLOW" >"$dir/workflows/component-release.yaml"
  run check_publish_no_cache "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_contains "the component publish Go cache is detected" "$output" \
    "component-release.yaml: job publish uses actions/setup-go"
  assert_contains "the component plan npm cache is detected" "$output" \
    "component-release.yaml: job plan uses actions/setup-node"
}

@test "a publishing job that uses a cache fails, naming the job" {
  local dir="$BATS_TEST_TMPDIR/github"
  copy_github "$dir"
  awk -v key="  build-and-push:" '
    $0 == key { in_job = 1 }
    in_job && /^  [#a-z0-9-]/ && $0 != key { in_job = 0 }
    { print }
    in_job && $0 == "    steps:" { print "      - uses: actions/cache@55cc8345863c7cc4c66a329aec7e433d2d1c52a9 # v6.1.0" }
  ' "$CI_YAML" >"$dir/workflows/ci.yaml"
  if cmp -s "$CI_YAML" "$dir/workflows/ci.yaml"; then
    fail "the fixture holds no cache step in build-and-push"
  fi
  run check_publish_no_cache "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check names build-and-push" "ci.yaml: job build-and-push uses actions/cache" "$output"
}

@test "a cache in a local action a publishing job uses fails, naming the action" {
  local dir="$BATS_TEST_TMPDIR/github"
  copy_github "$dir"
  printf '    - uses: actions/setup-go@b7ad1dad31e06c5925ef5d2fc7ad053ef454303e # v7\n' \
    >>"$dir/actions/registry-login/action.yaml"
  run check_publish_no_cache "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_contains "the check names component publication and the action" "$output" \
    "component-release.yaml: job publish uses actions/setup-go through .github/actions/registry-login"
}

@test "actions/cache/restore and a gha build cache in a publishing job fail, each named" {
  local dir="$BATS_TEST_TMPDIR/github"
  copy_github "$dir"
  awk -v key="  merge-operator-images:" '
    $0 == key { in_job = 1 }
    in_job && /^  [#a-z0-9-]/ && $0 != key { in_job = 0 }
    { print }
    in_job && $0 == "    steps:" {
      print "      - uses: actions/cache/restore@55cc8345863c7cc4c66a329aec7e433d2d1c52a9 # v6.1.0"
      print "      - uses: docker/build-push-action@263435318d21b8e681c14492fe198d362a7d2c83 # v6"
      print "        with:"
      print "          cache-from: type=gha"
    }
  ' "$CI_YAML" >"$dir/workflows/ci.yaml"
  if cmp -s "$CI_YAML" "$dir/workflows/ci.yaml"; then
    fail "the fixture holds no cache step in merge-operator-images"
  fi
  run check_publish_no_cache "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_eq "the check names merge-operator-images with each cache" \
    "ci.yaml: job merge-operator-images uses actions/cache/restore
ci.yaml: job merge-operator-images uses type=gha" "$output"
}

@test "a Buildx or QEMU step counts as a cache unless it turns its cache input off" {
  local dir="$BATS_TEST_TMPDIR/github" registry="actions/setup-docker-registry/action.yaml"
  local insert='
    $0 == key { in_job = 1 }
    in_job && /^  [#a-z0-9-]/ && $0 != key { in_job = 0 }
    { print }
    in_job && $0 == "    steps:" { print ENVIRON["STEP"] }
  '
  copy_github "$dir"
  STEP='      - name: QEMU without its image cache
        uses: docker/setup-qemu-action@0000000000000000000000000000000000000000
        with:
          cache-image: "false"' awk -v key="  build-and-push:" "$insert" "$CI_YAML" >"$dir/workflows/ci.yaml"
  if cmp -s "$CI_YAML" "$dir/workflows/ci.yaml"; then
    fail "the fixture holds no QEMU step in build-and-push"
  fi
  run check_publish_no_cache "$dir"
  assert_eq "a QEMU step with cache-image off and the Buildx step of the tree pass" "" "$output"
  assert_eq "the check exits 0" 0 "$status"

  STEP='      - uses: docker/setup-qemu-action@0000000000000000000000000000000000000000' \
    awk -v key="  build-and-push:" "$insert" "$dir/workflows/ci.yaml" >"$dir/workflows/ci.yaml.new"
  mv "$dir/workflows/ci.yaml.new" "$dir/workflows/ci.yaml"
  grep -vxF '        cache-binary: false' "$GITHUB_DIR/$registry" >"$dir/$registry"
  if cmp -s "$GITHUB_DIR/$registry" "$dir/$registry"; then
    fail "the fixture still turns cache-binary off in setup-docker-registry"
  fi
  run check_publish_no_cache "$dir"
  assert_eq "the check exits 1" 1 "$status"
  assert_contains "the check names the QEMU step without cache-image" "$output" \
    "ci.yaml: job build-and-push uses docker/setup-qemu-action"
  assert_contains "the check names merge-operator-images and setup-docker-registry" "$output" \
    "ci.yaml: job merge-operator-images uses docker/setup-buildx-action through .github/actions/setup-docker-registry"
}

@test "a quoted, upper-case or bare-dash cache step counts, and an opt-out outside with: does not" {
  local dir="$BATS_TEST_TMPDIR/github" sha=0000000000000000000000000000000000000000 i
  local insert='
    $0 == key { in_job = 1 }
    in_job && /^  [#a-z0-9-]/ && $0 != key { in_job = 0 }
    { print }
    in_job && $0 == "    steps:" { print ENVIRON["STEP"] }
  '
  local -a forms=(
    "a double-quoted Buildx reference"
    "a single-quoted QEMU reference"
    "an upper-case Buildx owner"
    "an upper-case actions/cache owner"
    "a Buildx step under a bare dash"
    "cache-binary: false under the step's env:"
    "cache-binary: false inside a block scalar of another input"
  )
  local -a wants=(
    docker/setup-buildx-action docker/setup-qemu-action docker/setup-buildx-action
    Actions/cache docker/setup-buildx-action docker/setup-buildx-action docker/setup-buildx-action
  )
  local -a steps=(
    "      - uses: \"docker/setup-buildx-action@$sha\""
    "      - uses: 'docker/setup-qemu-action@$sha'"
    "      - uses: Docker/setup-buildx-action@$sha"
    "      - uses: Actions/cache@$sha"
    "      -
        uses: docker/setup-buildx-action@$sha"
    "      - uses: docker/setup-buildx-action@$sha
        env:
          cache-binary: false"
    "      - uses: docker/setup-buildx-action@$sha
        with:
          driver-opts: |
            cache-binary: false"
  )
  copy_github "$dir"
  for i in "${!steps[@]}"; do
    STEP="${steps[$i]}" awk -v key="  build-and-push:" "$insert" "$CI_YAML" >"$dir/workflows/ci.yaml"
    run check_publish_no_cache "$dir"
    soft assert_eq "${forms[$i]} fails the check" 1 "$status"
    soft assert_eq "${forms[$i]} is named" "ci.yaml: job build-and-push uses ${wants[$i]}" "$output"
  done

  STEP="      -
        name: Buildx without its binary cache
        uses: docker/setup-buildx-action@$sha
        with:
          cache-binary: false" awk -v key="  build-and-push:" "$insert" "$CI_YAML" >"$dir/workflows/ci.yaml"
  run check_publish_no_cache "$dir"
  assert_eq "a bare-dash Buildx step with cache-binary off under with: passes" "" "$output"
  assert_eq "the check exits 0" 0 "$status"
}
