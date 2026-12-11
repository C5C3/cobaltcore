#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# The pins of the brownfield Kolla test bed (#1951) that Renovate follows:
#   - KOLLA_ANSIBLE_REF of hack/ci-kolla-deploy.sh, a digest of stable/2026.1
#     of kolla-ansible (git-refs);
#   - the commit of openstack.kolla in hack/ci-kolla-collections.yml, a digest
#     of stable/2026.1 of ansible-collection-kolla (git-refs);
#   - BASE_IMAGE of hack/ci-kolla-deploy.sh, ubuntu:24.04 at a digest (docker).
# Each match string matches its line of the committed file once and captures
# the committed digest. One package rule groups the three digest updates as
# brownfield-kolla without automerge on the weekly schedule; a second turns off
# every other update of ubuntu in hack/ci-kolla-deploy.sh. No custom manager
# reads hack/ci-kolla-constraints.txt, APT_SNAPSHOT of hack/ci-kolla-deploy.sh
# or a Galaxy collection of hack/ci-kolla-collections.yml: they move by hand.
#
# Usage: bin/bats tests/unit/renovate/kolla_pins_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"
DEPLOY="hack/ci-kolla-deploy.sh"
COLLECTIONS="hack/ci-kolla-collections.yml"
KOLLA_ANSIBLE="https://opendev.org/openstack/kolla-ansible"
KOLLA_COLLECTION="https://opendev.org/openstack/ansible-collection-kolla"

setup() {
  require_tool jq perl
}

# manager_of <text> — every custom manager with a match string that holds the
# text, one per line.
manager_of() {
  jq -c --arg needle "$1" '.customManagers[] | select(any(.matchStrings[]; contains($needle)))' "$RENOVATE_FILE"
}

# targets <entry> <file> — 1 when a managerFilePatterns entry matches the file.
targets() {
  local pattern found=0
  while IFS= read -r pattern; do
    pattern="${pattern#/}"
    pattern="${pattern%/}"
    if [ "$(PATTERN="$pattern" FILE="$2" perl -e 'print($ENV{FILE} =~ /$ENV{PATTERN}/ ? 1 : 0)')" = 1 ]; then
      found=1
    fi
  done < <(jq -r '.managerFilePatterns[]' <<<"$1")
  echo "$found"
}

# captures <entry> <file> <group> — every value the entry's first match
# string captures in the named group over the whole file, one per line.
captures() {
  REGEX="$(jq -r '.matchStrings[0]' <<<"$1")" GROUP="$3" \
    perl -0777 -ne 'while (/$ENV{REGEX}/g) { print $+{$ENV{GROUP}}, "\n" }' "$PROJECT_ROOT/$2"
}

@test "KOLLA_ANSIBLE_REF follows stable/2026.1 of kolla-ansible" {
  local entry expected
  entry="$(manager_of 'KOLLA_ANSIBLE_REF=')"
  assert_eq "one custom manager reads KOLLA_ANSIBLE_REF" 1 "$(jq -s length <<<"$entry")"
  assert_eq "it targets the deploy script" 1 "$(targets "$entry" "$DEPLOY")"
  assert_eq "through git-refs" git-refs "$(jq -r .datasourceTemplate <<<"$entry")"
  assert_eq "on stable/2026.1" stable/2026.1 "$(jq -r .currentValueTemplate <<<"$entry")"
  assert_eq "of kolla-ansible" "$KOLLA_ANSIBLE" "$(jq -r .depNameTemplate <<<"$entry")"
  assert_eq "the package is kolla-ansible" "$KOLLA_ANSIBLE" "$(jq -r .packageNameTemplate <<<"$entry")"
  expected="$(sed -n 's/^KOLLA_ANSIBLE_REF="\([a-f0-9]\{40\}\)"$/\1/p' "$PROJECT_ROOT/$DEPLOY")"
  assert_not_empty "the script pins a commit" "$expected"
  assert_eq "the match string captures the committed commit once" "$expected" \
    "$(captures "$entry" "$DEPLOY" currentDigest)"
}

@test "the openstack.kolla commit follows stable/2026.1 of ansible-collection-kolla" {
  local entry expected
  entry="$(manager_of 'ansible-collection-kolla')"
  assert_eq "one custom manager reads the collection's commit" 1 "$(jq -s length <<<"$entry")"
  assert_eq "it targets the collections file" 1 "$(targets "$entry" "$COLLECTIONS")"
  assert_eq "through git-refs" git-refs "$(jq -r .datasourceTemplate <<<"$entry")"
  assert_eq "on stable/2026.1" stable/2026.1 "$(jq -r .currentValueTemplate <<<"$entry")"
  assert_eq "of ansible-collection-kolla" "$KOLLA_COLLECTION" "$(jq -r .depNameTemplate <<<"$entry")"
  assert_eq "the package is ansible-collection-kolla" "$KOLLA_COLLECTION" "$(jq -r .packageNameTemplate <<<"$entry")"
  expected="$(awk -v url="$KOLLA_COLLECTION" '
    $0 == "  - name: " url { found = 1; next }
    found && $1 == "version:" { print $2; exit }
  ' "$PROJECT_ROOT/$COLLECTIONS")"
  assert_not_empty "the file pins a commit" "$expected"
  assert_eq "the match string captures the committed commit once" "$expected" \
    "$(captures "$entry" "$COLLECTIONS" currentDigest)"
}

@test "BASE_IMAGE follows the digest of ubuntu:24.04" {
  local entry line
  entry="$(manager_of 'BASE_IMAGE=')"
  assert_eq "one custom manager reads BASE_IMAGE" 1 "$(jq -s length <<<"$entry")"
  assert_eq "it targets the deploy script" 1 "$(targets "$entry" "$DEPLOY")"
  assert_eq "through docker" docker "$(jq -r .datasourceTemplate <<<"$entry")"
  assert_eq "with docker versioning" docker "$(jq -r .versioningTemplate <<<"$entry")"
  line="$(sed -n 's/^BASE_IMAGE="\(.*\)"$/\1/p' "$PROJECT_ROOT/$DEPLOY")"
  assert_not_empty "the script pins a base image" "$line"
  assert_eq "it captures the image once" "ubuntu" "$(captures "$entry" "$DEPLOY" depName)"
  assert_eq "with the committed tag" "${line%%@*}" "ubuntu:$(captures "$entry" "$DEPLOY" currentValue)"
  assert_eq "and the committed digest" "${line#*@}" "$(captures "$entry" "$DEPLOY" currentDigest)"
}

@test "the brownfield-kolla group moves digests only and never automerges" {
  local rule
  rule="$(jq -c '.packageRules[] | select(.groupName == "brownfield-kolla")' "$RENOVATE_FILE")"
  assert_eq "one rule names the group" 1 "$(jq -s length <<<"$rule")"
  assert_eq "it holds the three pins" \
    "$KOLLA_ANSIBLE,$KOLLA_COLLECTION,ubuntu" "$(jq -r '.matchPackageNames | join(",")' <<<"$rule")"
  assert_eq "in their two files" "$COLLECTIONS,$DEPLOY" "$(jq -r '.matchFileNames | sort | join(",")' <<<"$rule")"
  assert_eq "of the custom managers" custom.regex "$(jq -r '.matchManagers | join(",")' <<<"$rule")"
  assert_eq "digest updates only" digest "$(jq -r '.matchUpdateTypes | join(",")' <<<"$rule")"
  assert_eq "no automerge" false "$(jq -r .automerge <<<"$rule")"
  assert_eq "on the weekly schedule" "before 6am on monday" "$(jq -r '.schedule | join(",")' <<<"$rule")"
}

@test "every other update of ubuntu in the deploy script is off" {
  local rule
  rule="$(jq -c --arg f "$DEPLOY" '.packageRules[]
    | select(.enabled == false and (.matchFileNames // []) == [$f] and (.matchPackageNames // []) == ["ubuntu"])' "$RENOVATE_FILE")"
  assert_eq "one rule turns them off" 1 "$(jq -s length <<<"$rule")"
  assert_eq "major, minor and patch" "major,minor,patch" "$(jq -r '.matchUpdateTypes | sort | join(",")' <<<"$rule")"
  assert_eq "of the custom managers" custom.regex "$(jq -r '.matchManagers | join(",")' <<<"$rule")"
}

@test "no custom manager reads the pip constraints" {
  local entry found=""
  while IFS= read -r entry; do
    if [ "$(targets "$entry" hack/ci-kolla-constraints.txt)" = 1 ]; then
      found="$found$(jq -r '.depNameTemplate // .matchStrings[0]' <<<"$entry")"$'\n'
    fi
  done < <(jq -c '.customManagers[]' "$RENOVATE_FILE")
  assert_eq "hack/ci-kolla-constraints.txt moves by hand" "" "$found"
}

@test "no custom manager reads APT_SNAPSHOT or a Galaxy version" {
  local entry snapshot found=""
  snapshot="$(sed -n 's/^APT_SNAPSHOT="\(.*\)"$/\1/p' "$PROJECT_ROOT/$DEPLOY")"
  assert_not_empty "the script pins a snapshot" "$snapshot"
  while IFS= read -r entry; do
    if [ "$(targets "$entry" "$DEPLOY")" = 1 ] &&
      captures "$entry" "$DEPLOY" currentValue | grep -qxF "$snapshot"; then
      found="${found}APT_SNAPSHOT: $(jq -r '.depNameTemplate // .matchStrings[0]' <<<"$entry")"$'\n'
    fi
    if [ "$(targets "$entry" "$COLLECTIONS")" = 1 ] &&
      [ "$(jq -r '.depNameTemplate // ""' <<<"$entry")" != "$KOLLA_COLLECTION" ]; then
      found="${found}collections: $(jq -r '.depNameTemplate // .matchStrings[0]' <<<"$entry")"$'\n'
    fi
  done < <(jq -c '.customManagers[]' "$RENOVATE_FILE")
  assert_eq "APT_SNAPSHOT and the Galaxy versions move by hand" "" "$found"
}
