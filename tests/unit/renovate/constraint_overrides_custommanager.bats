#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify renovate.json has the overrides/<release>/constraints.txt (PyPI)
# customManager:
#   - a customManagers entry targeting overrides/<release>/constraints.txt whose
#     matchStrings regex extracts (depName, version) per `package===x.y.z` pin
#     and leaves the `-package` removal lines alone
#   - datasource=pypi, versioning=pep440
#   - a paired packageRule set that disables majors and raises minor/patch as a
#     reviewed PR rather than automerging them
#
# The file is where a pin lands for a package upper-constraints.txt does not
# carry (lhafile, the LHA reader the image_decompression import plugin needs).
# Those pins reach the runtime service image, so an untracked one silently rots
# and a CVE against it cannot be answered from the tree.
#
# Usage: bin/bats tests/unit/renovate/constraint_overrides_custommanager.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"

@test "constraints.txt customManager uses datasource=pypi, versioning=pep440" {
  require_tool jq

  local entry
  entry="$(jq -c '.customManagers[]
    | select((.managerFilePatterns // []) | join(",") | contains("constraints"))' \
    "$RENOVATE_FILE")"

  if [ -z "$entry" ]; then
    fail "no customManagers entry targeting overrides/*/constraints.txt"
  fi

  assert_eq "constraints customManager.datasourceTemplate is pypi" \
    "pypi" \
    "$(jq -r '.datasourceTemplate' <<<"$entry")"
  assert_eq "constraints customManager.versioningTemplate is pep440" \
    "pep440" \
    "$(jq -r '.versioningTemplate' <<<"$entry")"
  assert_eq "constraints customManager has a depName capture (no fixed depNameTemplate)" \
    "null" \
    "$(jq -r '.depNameTemplate // "null"' <<<"$entry")"
}

@test "constraints.txt regex captures every === pin and skips -package lines" {
  # EVERY release's overrides file is checked, not just the default release's:
  # overrides/<release>/constraints.txt exists precisely so releases can diverge,
  # so a pin shape the regex misses (a PEP 440 .postN, rcN or four-segment
  # version) could otherwise land in one release and go untracked while this test
  # stays green against another.
  local candidate files=0
  for candidate in "$PROJECT_ROOT"/overrides/*/constraints.txt; do
    [ -f "$candidate" ] || continue
    files=$((files + 1))
  done
  require_tool jq perl

  local entry match_string
  entry="$(jq -c '.customManagers[]
    | select((.managerFilePatterns // []) | join(",") | contains("constraints"))' \
    "$RENOVATE_FILE")"
  match_string="$(jq -r '.matchStrings[0]' <<<"$entry")"

  local overrides all_captured=""
  for overrides in "$PROJECT_ROOT"/overrides/*/constraints.txt; do
    [ -f "$overrides" ] || continue
    local rel captured pinned captured_count
    rel="${overrides#"$PROJECT_ROOT"/}"

    # A pattern Perl cannot compile leaves the capture empty, and the check
    # below reports it.
    captured="$(REGEX="$match_string" FILE="$overrides" perl -e '
      my $re = $ENV{REGEX};
      local $/; open my $fh, "<", $ENV{FILE} or die $!;
      my $content = <$fh>;
      my @hits;
      while ($content =~ /$re/gm) { push @hits, $+{depName} . "=" . $+{currentValue}; }
      print join("\n", @hits);
    ')" || true
    all_captured="${all_captured}${captured}
"

    soft assert_not_contains "regex ignores the -package removal lines in $rel" \
      "$captured" "horizon="

    # Every pinned line in the file must be captured, so a future pin cannot be
    # added past the manager's reach without this test noticing.
    pinned="$(grep -cE '^[A-Za-z0-9._-]+===' "$overrides" || true)"
    captured_count="$(grep -c . <<<"$captured" || true)"
    soft assert_eq "every === pin in $rel is captured" \
      "$pinned" "$captured_count"
  done

  assert_gte "at least one overrides/*/constraints.txt was checked" "$files" 1
  assert_contains "regex captures the lhafile pin the service image installs" \
    "$all_captured" "lhafile="
}

@test "packageRules disable major constraint bumps, review minor/patch" {
  require_tool jq

  local major_rule minor_rule
  major_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("overrides/**/constraints.txt")) != null
        and (((.matchUpdateTypes // []) | index("major")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  minor_rule="$(jq -c '.packageRules[]
    | select(
        ((.matchFileNames // []) | index("overrides/**/constraints.txt")) != null
        and (((.matchUpdateTypes // []) | index("minor")) != null)
      )' "$RENOVATE_FILE" | head -1)"

  if [ -z "$major_rule" ]; then
    fail "no packageRule scoping major updates for overrides/**/constraints.txt"
  else
    assert_eq "major constraint-override updates are disabled" \
      "false" \
      "$(jq -r '.enabled' <<<"$major_rule")"
  fi

  if [ -z "$minor_rule" ]; then
    fail "no packageRule scoping minor/patch updates for constraints.txt"
  fi

  # These pins land in the runtime service image and parse attacker-supplied
  # archive bytes, so the bump is a reviewed PR rather than an automerge.
  assert_eq "minor/patch constraint-override updates are not automerged" \
    "false" \
    "$(jq -r '.automerge' <<<"$minor_rule")"
  assert_eq "minor/patch constraint-override rule waits minimumReleaseAge=7 days" \
    "7 days" \
    "$(jq -r '.minimumReleaseAge' <<<"$minor_rule")"
  assert_contains "minor/patch constraint-override rule groupName mentions PyPI" \
    "$(jq -r '.groupName' <<<"$minor_rule")" \
    "PyPI"
}
