#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the workflow side of the change classes: every filter of
# .github/ci-filters.yaml is declared, handed to the resolver and consumed,
# every job of ci.yaml gates on its own flag, and no job reads an output the
# changes job does not export.
#
# Every mistake this file looks for is silent. GitHub Actions resolves an
# unknown `needs.<job>.outputs.<name>` to the empty string rather than failing,
# so a renamed output or an undeclared filter leaves a job skipped on every
# pull request from then on, and the pipeline stays green while it stops testing
# something. The resolver's own behaviour is pinned separately, in
# tests/unit/ci/resolve_changes_scenarios.bats.
#
# Usage: bin/bats tests/unit/ci/change_classes_wiring.bats

load '../../lib/bats/common'

CI_YAML="$PROJECT_ROOT/.github/workflows/ci.yaml"
ACTIONLINT_CONFIG="$PROJECT_ROOT/.github/actionlint.yaml"

# The real list from the ci.yaml resolve step env block.
ALL_OPS="keystone c5c3 horizon glance placement barbican ovn neutron cinder nova"

# shellcheck source=tests/lib/ci_resolve.sh
source "$PROJECT_ROOT/tests/lib/ci_resolve.sh"
# shellcheck source=tests/lib/ci_yaml.sh
source "$PROJECT_ROOT/tests/lib/ci_yaml.sh"

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# Echo every filter key of .github/ci-filters.yaml, one per line.
declared_filters() {
  filter_names
}

# Echo the path globs filter <name> lists, one per line, without their quotes.
filter_paths() {
  filter_block "$1" | sed -n 's/^  - //p' | tr -d "'"
}

# Echo every filter name the resolver reads by a literal name, one per line.
# The names it builds at runtime (filter_on "$op", "image_${svc}", ...) are
# covered by test_every_filter_steers_something instead.
resolver_filters() {
  grep -v '^[[:space:]]*#' "$PROJECT_ROOT/hack/ci-resolve-changes.sh" |
    grep -oE 'filter_on [a-z0-9_]+' | sed 's/^filter_on //' | sort -u
}

# Echo the operator names the resolve step env var <name> carries in <file>,
# one per line, sorted and deduplicated.
resolve_env_operators() {
  local name="$1" file="$2"
  grep -oE "^          ${name}: .*$" "$file" | sed "s/^ *${name}: //" |
    tr ' ' '\n' | sort -u
}

# Echo the operators that ship an OpenStack service image, one per line: the
# keys of releases/*/source-refs.yaml that <file> also names in ALL_OPERATORS.
# Needs yq.
service_image_operators() {
  local file="$1" f
  comm -12 <(resolve_env_operators ALL_OPERATORS "$file") \
    <(for f in "$PROJECT_ROOT"/releases/*/source-refs.yaml; do
      yq -r 'keys | .[]' "$f"
    done | sort -u)
}


# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "every declared filter reaches the resolver, and nothing else does" {
  local declared unknown="" name
  declared=$(declared_filters | sort)
  assert_not_empty "ci-filters.yaml declares filters" "$declared"

  # The paths-filter step reads the file, and the resolve step gets the names
  # of the filters that matched in one value. A per-filter FILTER_ line left
  # beside it would be a second wiring that drifts from the file.
  assert_contains "the paths-filter step reads ci-filters.yaml" \
    "$(job_block changes)" "          filters: .github/ci-filters.yaml"
  assert_contains "the resolve step gets the matched filter names" \
    "$(job_step changes "Resolve effective changes")" \
    'MATCHED_FILTERS: ${{ steps.filter.outputs.changes }}'
  assert_eq "no filter is passed one by one" "0" \
    "$(grep -c '^          FILTER_[a-z0-9_]*:' "$CI_YAML")"

  # A name the resolver reads that no filter declares stays false for ever.
  for name in $(resolver_filters); do
    grep -qx -- "$name" <<<"$declared" || unknown="${unknown} ${name}"
  done
  assert_eq "every filter the resolver reads by name is declared" "" "$unknown"

  # The matched names arrive as one JSON array; each must resolve exactly like
  # its own FILTER_<name>=true, and a value that is no such array fails.
  for name in tests_chaos image_keystone e2e_shared; do
    assert_eq "MATCHED_FILTERS [\"$name\"] resolves like FILTER_$name=true" \
      "$(resolve_outputs refs/heads/main "$ALL_OPS" "FILTER_${name}=true")" \
      "$(resolve_outputs refs/heads/main "$ALL_OPS" "MATCHED_FILTERS=[\"${name}\"]")"
  done
  assert_eq "an empty match resolves like no filter at all" \
    "$(resolve_outputs refs/heads/main "$ALL_OPS")" \
    "$(resolve_outputs refs/heads/main "$ALL_OPS" 'MATCHED_FILTERS=[]')"
  assert_eq "a value that is not an array of names fails the step" \
    "resolve script exited 1" \
    "$(resolve_outputs refs/heads/main "$ALL_OPS" 'MATCHED_FILTERS={"tests_chaos":true}')"
  assert_eq "a name that is no filter key fails the step" \
    "resolve script exited 1" \
    "$(resolve_outputs refs/heads/main "$ALL_OPS" 'MATCHED_FILTERS=["../x"]')"
}

@test "an edit to a workflow ci.yaml calls runs the job that calls it" {
  # A workflow that moved out of ci.yaml takes its edits out of the reach of
  # ci_plumbing, which lists ci.yaml: unless a filter that switches a job on
  # lists the file, a pull request that edits it runs nothing that uses it.
  # actionlint lints every edit and publish_legacy acts on a push alone, so
  # neither counts.
  local wf rel name listed missing=""
  while IFS= read -r wf; do
    rel=".github/workflows/${wf##*/}"
    [ "$rel" = ".github/workflows/ci.yaml" ] && continue
    listed=""
    for name in $(declared_filters); do
      case "$name" in actionlint | publish_legacy) continue ;; esac
      if filter_paths "$name" | grep -qxF -- "$rel"; then
        listed="$name"
        break
      fi
    done
    [ -n "$listed" ] || missing="${missing} ${rel}"
  done < <(ci_workflows)
  assert_eq "every called workflow is listed by a filter that runs a job" "" "$missing"
}

@test "every filter moves at least one output" {
  # A filter the resolver does not read is not an error anywhere: it defaults to
  # false, the paths it names stop scheduling anything, and the only symptom is
  # a job that quietly stops running. Rather than grep for a name the resolver
  # builds at runtime (filter_on constructs FILTER_<name>), set each filter on
  # its own and require the output to differ from the all-false baseline.
  local baseline
  baseline=$(resolve_outputs refs/heads/main "$ALL_OPS")

  # Two classes cannot move an output on their own, and are checked below
  # instead: publish_legacy is read on push events only, and the per-service
  # Tempest filters narrow a matrix that tempest_src has to switch on first.
  local exempt=" publish_legacy tempest_keystone tempest_glance tempest_barbican tempest_neutron tempest_cinder tempest_nova "

  local name inert=""
  for name in $(declared_filters); do
    case "$exempt" in *" $name "*) continue ;; esac
    if [ "$(resolve_outputs refs/heads/main "$ALL_OPS" "FILTER_${name}=true")" = "$baseline" ]; then
      inert="${inert} ${name}"
    fi
  done
  assert_eq "no filter resolves to nothing at all" "" "$inert"

  # publish_legacy exists so a push to main publishes the operator set it
  # publishes today; it is ignored on pull requests by design.
  assert_eq "publish_legacy is inert on a pull request" \
    "$baseline" "$(resolve_outputs refs/heads/main "$ALL_OPS" FILTER_publish_legacy=true)"
  assert_contains "publish_legacy fills the publish matrix on a push" \
    "$(resolve_outputs refs/heads/main "$ALL_OPS" EVENT_NAME=push FILTER_publish_legacy=true)" \
    'e2e-operators={"operator":["keystone","c5c3","horizon","glance","placement","barbican","ovn","neutron","cinder","nova"]}'

  # A tests/tempest/<svc>-*/ edit matches tempest_src as well, so the pair is
  # what CI ever sees; what the per-service filter has to do is narrow.
  assert_contains "tempest_src alone runs every service" \
    "$(resolve_outputs refs/heads/main "$ALL_OPS" FILTER_tempest_src=true)" \
    'tempest-services=["keystone","glance","barbican","neutron","cinder","nova"]'
  local svc
  for svc in keystone glance barbican neutron cinder nova; do
    soft assert_contains "tempest_${svc} narrows the matrix to ${svc}" \
      "$(resolve_outputs refs/heads/main "$ALL_OPS" FILTER_tempest_src=true "FILTER_tempest_${svc}=true")" \
      "tempest-services=[\"${svc}\"]"
  done
}

@test "SERVICE_OPERATORS names every operator that ships a service image" {
  require_tool yq

  # The resolver derives changed-services and the per-service e2e legs from this
  # list. An operator that ships a service image but is missing here never gets
  # its image rebuilt for a pull request that changes it.
  #
  # The expectation is the source-refs keys that ALL_OPERATORS also names, not
  # every key: issue #979 onboards a service in phases (image, operator, CI), so
  # its image lands a phase before its operator. Until the operator is in
  # ALL_OPERATORS there is no e2e leg the resolver could derive from the key,
  # and the key joins this expectation with the commit that adds the operator.
  local from_yaml from_ci
  from_yaml=$(service_image_operators "$CI_YAML" | tr '\n' ' ' | sed 's/ *$//')
  from_ci=$(resolve_env_operators SERVICE_OPERATORS "$CI_YAML" |
    tr '\n' ' ' | sed 's/ *$//')

  assert_eq "SERVICE_OPERATORS matches the source-refs keys that name an operator" \
    "$from_yaml" "$from_ci"
}

@test "an operator that ships a service image cannot fall out of the list" {
  require_tool yq

  # Guard the guard, on a fixture written for this check: glance holds a
  # source-refs key and is named as an operator, so leaving it out of
  # SERVICE_OPERATORS has to come out as a mismatch. ovn is an operator with
  # no source-refs key and stays out of the expectation.
  local fixture expected from_fixture
  fixture=$(mktemp "$BATS_TEST_TMPDIR/fixture.XXXXXX")
  cat >"$fixture" <<'YAML'
          ALL_OPERATORS: keystone glance ovn
          SERVICE_OPERATORS: keystone
YAML

  expected=$(service_image_operators "$fixture" | tr '\n' ' ' | sed 's/ *$//')
  from_fixture=$(resolve_env_operators SERVICE_OPERATORS "$fixture" |
    tr '\n' ' ' | sed 's/ *$//')
  rm -f "$fixture"

  assert_eq "an operator that ships no service image is not expected" \
    "glance keystone" "$expected"
  # The guard compares exactly these two strings, so what proves it catches
  # the omission is that they differ here. A second pipeline computed in this
  # function would keep passing after the guard's own comparison changed.
  assert_eq "the fixture's SERVICE_OPERATORS does not match the expectation" \
    "differs" "$([ "$expected" = "$from_fixture" ] && echo same || echo differs)"
}

@test "ALL_OPERATORS names every operator module and nothing else" {
  # ALL_OPERATORS is the sole source of the e2e-operators matrix and of both Go
  # test matrices. An operator module missing from it compiles and ships with no
  # go test leg and no e2e leg; a name without a module schedules legs that
  # fail on a directory that does not exist. operators/shared/ is the chart
  # library and carries no go.mod, so it stays out of both lists.
  local expected actual f
  expected=$(for f in "$PROJECT_ROOT"/operators/*/go.mod; do
    [ -f "$f" ] && basename "$(dirname "$f")"
  done | LC_ALL=C sort)
  actual=$(resolve_env_operators ALL_OPERATORS "$CI_YAML" | LC_ALL=C sort)

  assert_not_empty "operators/*/go.mod names at least one module" "$expected"
  assert_not_empty "ALL_OPERATORS names at least one operator" "$actual"
  assert_eq "ALL_OPERATORS names every operators/*/go.mod module and nothing else" \
    "$expected" "$actual"

  # The resolver header lists the steps of adding an operator and names this
  # file as the one that fails when a step is missed.
  assert_file_matches "the resolver header lists the steps of adding an operator" \
    "$PROJECT_ROOT/hack/ci-resolve-changes.sh" "To add a new operator"
}

# Echo the body of the .codecov.yml flag <name>: the lines after its
# `    - name: <name>` line up to the next flag or the next top-level key.
codecov_flag_block() {
  awk -v key="    - name: $1" '
    $0 == key { in_block = 1; next }
    in_block && (/^    - name: / || /^[#a-z]/) { exit }
    in_block { print }
  ' "$PROJECT_ROOT/.codecov.yml"
}

@test ".codecov.yml declares a unit, integration, e2e, chaos and tempest flag per test target" {
  # The test and test-integration jobs upload coverage under a flag named after
  # the matrix target, and the e2e-operator, e2e-chaos and tempest jobs under
  # <family>-<operator> and <family>-common. Each declared flag scopes that
  # coverage to the target's tree and carries it forward across pull requests
  # that skip the target, so a target added without all five blocks uploads
  # under a flag .codecov.yml does not describe, and nothing fails.
  local name prefix flag block tree
  for name in common $(resolve_env_operators ALL_OPERATORS "$CI_YAML"); do
    if [ "$name" = "common" ]; then
      tree="- internal/common/"
    else
      tree="- operators/${name}/"
    fi
    for prefix in unit integration e2e chaos tempest; do
      flag="${prefix}-${name}"
      block=$(codecov_flag_block "$flag")
      soft assert_not_empty "the ${flag} flag is declared" "$block"
      soft assert_contains "${flag} scopes to its tree" "$block" "$tree"
      soft assert_contains "${flag} carries forward" "$block" "carryforward: true"
    done
  done

  assert_file_contains_fixed "the unit job uploads under its target's flag" \
    "$CI_YAML" 'flags: unit-${{ matrix.target }}'
  assert_file_contains_fixed "the integration job uploads under its target's flag" \
    "$CI_YAML" 'flags: integration-${{ matrix.target }}'
}

@test "the Codecov statuses count the unit and integration flags alone" {
  # The e2e, chaos and Tempest flags report without gating: a leg that did not
  # run, or a suite that reaches less code than before, must not turn a status
  # red. An unscoped status counts every flag, so each status lists its flags.
  require_tool yq
  local codecov="$PROJECT_ROOT/.codecov.yml" expected name status listed
  expected=$(for name in common $(resolve_env_operators ALL_OPERATORS "$CI_YAML"); do
    echo "unit-${name}"
    echo "integration-${name}"
  done | LC_ALL=C sort)
  assert_eq "there are 22 unit and integration flags" "22" "$(grep -c . <<<"$expected")"
  for status in project patch; do
    listed=$(yq ".coverage.status.${status}.default.flags[]" "$codecov" | LC_ALL=C sort)
    soft assert_eq "the ${status} status lists the unit and integration flags" "$expected" "$listed"
    soft assert_eq "the ${status} status names no e2e, chaos or tempest flag" "" \
      "$(grep -E '^(e2e|chaos|tempest)-' <<<"$listed" || true)"
  done

  assert_eq "there are three components" "3" \
    "$(yq '.component_management.individual_components | length' "$codecov")"
  assert_eq "every component counts the unit and integration flags alone" \
    "common ^unit-,^integration-
controllers ^unit-,^integration-
webhooks ^unit-,^integration-" \
    "$(yq '.component_management.individual_components[] | .component_id + " " + ((.flag_regexes // []) | join(","))' "$codecov")"
}

# Echo the body of the step <name> of the ci.yaml job <job>: the lines after
# its `      - name: <name>` line up to the next step or comment.
job_step_body() {
  job_step "$1" "$2"
}

@test "e2e-operator, e2e-chaos and tempest collect and upload their operator coverage before teardown" {
  # The collector needs the cluster, so it runs before "Delete kind cluster",
  # which stays last. Each job names its own family, and the upload sends the
  # profiles the collector names under their flags and nothing it finds.
  local pair job family block collect upload
  for pair in e2e-operator:e2e e2e-chaos:chaos tempest:tempest; do
    job="${pair%%:*}"
    family="${pair#*:}"
    block=$(job_block "$job")
    soft assert_contains "$job sets up Go for go tool covdata" "$block" \
      "uses: actions/setup-go@b7ad1dad31e06c5925ef5d2fc7ad053ef454303e # v7"
    soft assert_contains "$job takes the Go version from go.work" "$block" "go-version-file: go.work"
    soft assert_eq "the last three steps of $job collect, upload and delete the cluster" \
      "      - name: Collect operator coverage
      - name: Upload operator coverage
      - name: Delete kind cluster" \
      "$(grep -E '^      - ' <<<"$block" | tail -n 3)"

    collect=$(job_step_body "$job" "Collect operator coverage")
    soft assert_contains "$job: the collect step has the id the upload reads" "$collect" "id: coverage"
    soft assert_contains "$job: the collect step runs after a failure too" "$collect" "if: always()"
    soft assert_contains "$job: the collect step never fails the job" "$collect" "continue-on-error: true"
    soft assert_contains "$job: a cancelled run skips the scale-down" "$collect" \
      "SCALE_DOWN: \${{ job.status != 'cancelled' }}"
    soft assert_contains "$job: the collect step names the ${family} family" "$collect" \
      "run: hack/ci-collect-e2e-coverage.sh ${family}"

    upload=$(job_step_body "$job" "Upload operator coverage")
    soft assert_contains "$job: the upload runs when the collector found a profile" "$upload" \
      "if: always() && steps.coverage.outputs.found == 'true'"
    soft assert_contains "$job: the upload uses the pinned Codecov action" "$upload" \
      "uses: codecov/codecov-action@303a32d7a59b442fa8d48b6a1cc6825c09c847a5 # v7"
    soft assert_contains "$job: the upload sends the collector's files" "$upload" \
      'files: ${{ steps.coverage.outputs.files }}'
    soft assert_contains "$job: the upload names the collector's flags" "$upload" \
      'flags: ${{ steps.coverage.outputs.flags }}'
    soft assert_contains "$job: the upload searches for nothing else" "$upload" "disable_search: true"
    soft assert_contains "$job: a failed upload never fails the job" "$upload" "fail_ci_if_error: false"
  done
  assert_eq "no other job runs the collector" "3" \
    "$(ci_workflows | xargs cat | grep -c '^        run: hack/ci-collect-e2e-coverage.sh ')"
}

@test "each job reads the output that belongs to it" {
  local job
  for job in e2e-infra e2e-chaos e2e-prometheus e2e-controlplane \
    e2e-controlplane-sso e2e-external-keystone e2e-autoscaling e2e-multicluster \
    e2e-operator-upgrade tempest actionlint; do
    soft assert_contains "$job gates on needs.changes.outputs.$job" \
      "$(job_block "$job")" "needs.changes.outputs.${job} == 'true'"
  done

  assert_contains "build-e2e-images gates on its own union flag" \
    "$(job_block build-e2e-images)" "needs.changes.outputs.build-e2e-images == 'true'"
  assert_contains "e2e-operator gates on the operator matrix" \
    "$(job_block e2e-operator)" "needs.changes.outputs.has-e2e-operators == 'true'"
}

@test "no job inspects the label set itself" {
  # run-chaos used to be read inline in the e2e-chaos `if:`. With five labels
  # that pattern would put label logic in five places and leave the resolver's
  # own view of them incomplete.
  assert_eq "no job reads github.event.pull_request.labels" "0" \
    "$(ci_workflows | xargs cat | grep -cF 'contains(github.event.pull_request.labels')"
  assert_file_matches "the resolver is handed the label set" "$CI_YAML" \
    "PR_LABELS: \${{ toJSON(github.event.pull_request.labels.\*.name) }}"
}

@test "the always-on gates skip a run that resolved to nothing" {
  local job
  for job in shellcheck feature-ids review-markers verify-invalid-cr-fixtures \
    chainsaw-lint; do
    soft assert_contains "$job skips a no-op run" \
      "$(job_block "$job")" "needs.changes.outputs.noop != 'true'"
  done

  # test-shell is deliberately exempt: it carries no `if:` at all so a breakage
  # that lands on main fails main's own run. tests/unit/ci/test_shell_event_guard.bats
  # pins that; asserting the absence here too would duplicate it.
  assert_not_contains "test-shell is not gated on the resolver" \
    "$(job_block test-shell)" "needs.changes.outputs"
}

@test "the unit and envtest matrices follow the changed operators" {
  local matrix_line
  matrix_line=$(grep -c 'matrix: ${{ fromJson(needs.changes.outputs.test-targets) }}' "$CI_YAML")
  assert_eq "both test matrices read test-targets" "2" "$matrix_line"
  assert_file_not_matches "the hardcoded nine-target list is gone" \
    "$CI_YAML" "target: \[common, keystone"
}

@test "a non-CI label event gets a concurrency group of its own" {
  local group
  group=$(grep -A2 '^concurrency:$' "$CI_YAML" | grep 'group:')

  assert_contains "a labeled event is routed by the label name" \
    "$group" "github.event.action == 'labeled'"
  assert_contains "a ci: label stays in the pull request's own group" \
    "$group" "startsWith(github.event.label.name, 'ci:')"
  assert_contains "the run-chaos alias stays in it too" \
    "$group" "github.event.label.name != 'run-chaos'"
  assert_contains "everything else gets a group of its own" \
    "$group" "format('noop-{0}', github.run_id)"
  # A night in main's push group would delay main's publish or be cancelled by
  # the next push, so the normal group names the event.
  assert_contains "the normal group is per ref, workflow and event" \
    "$group" "|| format('{0}-{1}-{2}', github.ref, github.workflow, github.event_name) }}"
  assert_eq "only a pull request cancels the run in flight" \
    "  cancel-in-progress: \${{ github.event_name == 'pull_request' }}" \
    "$(grep -A2 '^concurrency:$' "$CI_YAML" | grep 'cancel-in-progress:')"
}

@test "the Tempest matrix generator is told which services to emit" {
  assert_file_matches "the generator step threads TEMPEST_SERVICES" "$CI_YAML" \
    "TEMPEST_SERVICES: \${{ join(fromJson(steps.result.outputs.tempest-services), ' ') }}"
  assert_file_matches "the generator reads it" \
    "$PROJECT_ROOT/hack/ci-generate-tempest-matrix.sh" "TEMPEST_SERVICES"
}

@test "a bump of the Tempest pins runs the Tempest legs" {
  # images_base rebuilds the Tempest image when releases/** changes, but only
  # tempest_src switches the tempest job on. Without the pin file in
  # tempest_src, a plugin bump merges without a leg running it (#1127).
  assert_contains "tempest_src lists the Tempest and plugin pins" \
    "$(filter_paths tempest_src)" "releases/*/test-refs.yaml"
  assert_contains "images_base still rebuilds the Tempest image on a pin bump" \
    "$(filter_paths images_base)" "releases/**"
}

@test "the actionlint job pins and verifies the binary it installs" {
  local block
  block=$(job_block actionlint)
  assert_not_empty "the job exists" "$block"
  assert_contains "the version is pinned" "$block" "ACTIONLINT_VERSION: "
  assert_contains "the download is checksummed" "$block" "sha256sum --check --strict"

  local sha
  sha=$(grep -oE 'ACTIONLINT_SHA256: [0-9a-f]+' "$CI_YAML" | awk '{print $2}')
  assert_eq "the checksum is a full sha256" "64" "${#sha}"

  # actionlint validates runs-on against GitHub's own label list plus the
  # built-in `self-hosted`. Every workflow uses only those, so no custom pool
  # is declared, and a job on any other pool fails the lint: a stale
  # .github/actionlint.yaml would keep a label lintable after the pool behind
  # it is gone.
  local config=absent
  [ -e "$ACTIONLINT_CONFIG" ] && config=present
  assert_eq "no custom runner pool is declared" "absent" "$config"

  # The Blacksmith pool is retired. actionlint catches its runner labels, not
  # its useblacksmith/* actions, so neither may appear under .github/.
  local hits
  hits=$(grep -rilE 'blacksmith' "$PROJECT_ROOT/.github" || true)
  assert_eq "nothing under .github/ uses Blacksmith" "" "$hits"
}

# zizmor_rules <zizmor.yml>
# Echoes one line per rule under rules:, "<rule> commented|uncommented
# <body>", where commented says a comment line comes before the rule and the
# body is its value lines joined by spaces.
zizmor_rules() {
  awk '
    function flush() { if (rule != "") print rule " " (c ? "commented" : "uncommented") body }
    /^rules:/ { in_rules = 1; next }
    in_rules && /^[^ #]/ { exit }
    in_rules && /^  #/ { commented = 1; next }
    in_rules && /^  [a-z-]+:$/ {
      flush()
      rule = $1
      sub(/:$/, "", rule)
      c = commented
      commented = 0
      body = ""
      next
    }
    in_rules && /^    / { line = $0; sub(/^ +/, "", line); body = body " " line; next }
    END { flush() }
  ' "$1"
}

ZIZMOR_RULES="self-repository commented disable: true
cache-poisoning commented ignore: - ci.yaml
superfluous-actions commented ignore: - ci.yaml
dangerous-triggers commented ignore: - operator-upgrade.yaml"

@test "the zizmor job pins and verifies the binary it installs" {
  local block
  block=$(job_block zizmor)
  assert_not_empty "the job exists" "$block"
  assert_contains "the version is pinned" "$block" "ZIZMOR_VERSION: "
  local sha
  sha=$(grep -oE 'ZIZMOR_SHA256: [0-9a-f]+' "$CI_YAML" | awk '{print $2}')
  assert_eq "the checksum is a full sha256" "64" "${#sha}"
  assert_contains "a failed download fails the step" "$block" "curl -fsSL -o /tmp/zizmor.tar.gz"
  assert_contains "and exits 1 with an error" "$block" \
    '{ echo "::error::the download of zizmor ${ZIZMOR_VERSION} failed"; exit 1; }'
  assert_contains "the binary is unpacked from the archive root" "$block" \
    "sudo tar -xzf /tmp/zizmor.tar.gz -C /usr/local/bin zizmor"
  assert_before "the checksum is verified before the archive is unpacked" \
    "$(grep -n 'sha256sum --check --strict' <<<"$block" | head -1 | cut -d: -f1)" \
    "$(grep -n 'tar -xzf' <<<"$block" | head -1 | cut -d: -f1)"
  assert_contains "the audit runs offline over .github" "$block" "run: zizmor --offline .github"
  assert_contains "the job has an 8-minute wall" "$block" "timeout-minutes: 8"
  assert_contains "the job reads the repository only" "$block" "      contents: read"
  assert_eq "the job runs when actionlint does" \
    "$(grep -E '^    if:' <<<"$(job_block actionlint)")" "$(grep -E '^    if:' <<<"$block")"
}

@test "zizmor.yml accepts the four finding classes, each under its reason, and nothing else" {
  assert_eq "the four rules, each with a comment" \
    "$ZIZMOR_RULES" "$(zizmor_rules "$PROJECT_ROOT/.github/zizmor.yml")"

  local copy="$BATS_TEST_TMPDIR/zizmor.yml"
  cp "$PROJECT_ROOT/.github/zizmor.yml" "$copy"
  printf '  unpinned-uses:\n    disable: true\n' >>"$copy"
  assert_contains "a fifth rule without a reason shows" "$(zizmor_rules "$copy")" \
    "unpinned-uses uncommented disable: true"
}

@test "the one inline zizmor ignore is the github-env one of setup-test-deps, with its reason" {
  local hits
  hits=$(grep -rn 'zizmor: ignore\[' "$PROJECT_ROOT/.github" || true)
  assert_eq "one line under .github/ carries an inline ignore" "1" "$(grep -c . <<<"$hits")"
  assert_contains "it is in setup-test-deps" "$hits" ".github/actions/setup-test-deps/action.yaml:"
  assert_contains "it accepts github-env and gives the reason on the same line" "$hits" \
    "run: | # zizmor: ignore[github-env] the line appended to GITHUB_PATH is the constant \${HOME}/.local/bin"
}

@test "every needs.changes.outputs.<name> a job reads is exported" {
  # The mechanical guard: an unexported name is not an error in Actions, it is
  # the empty string, and the job it gates simply never runs again.
  local referenced exported missing=""
  referenced=$(grep -oE 'needs\.changes\.outputs\.[a-z0-9-]+' "$CI_YAML" |
    sed 's/.*outputs\.//' | sort -u)
  exported=$(awk '
    /^    outputs:$/ { in_block = 1; next }
    in_block && /^    [a-z]/ { exit }
    in_block && /:/ { sub(/:.*/, "", $1); print $1 }
  ' "$CI_YAML" | sort -u)

  local name
  for name in $referenced; do
    grep -qx -- "$name" <<<"$exported" || missing="${missing} ${name}"
  done
  assert_eq "no job reads an output the changes job does not export" "" "$missing"
}
