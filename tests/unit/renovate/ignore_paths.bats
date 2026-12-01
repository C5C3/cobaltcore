#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that no ignorePaths entry of renovate.json hides a tracked file that
# a customManager reads. Renovate drops the files ignorePaths matches before
# it applies the file patterns of any manager, custom managers included, so a
# pin in such a file stops receiving updates without an error.
#
# The test reads the forms the list uses: a literal path with an optional
# **/ in front and an optional /** behind, and the substring comparison that
# Renovate makes as well. Any other form fails the test, so a new one has to
# be added here first.
#
# Usage: bin/bats tests/unit/renovate/ignore_paths.bats

load '../../lib/bats/common'

RENOVATE_FILE="$PROJECT_ROOT/renovate.json"

@test "no ignorePaths entry hides a file that a customManager reads" {
  require_tool git jq perl

  # Plain assignments without a pipe, so a failing git or jq ends the test.
  local tracked patterns ignores hidden line
  tracked="$(git -C "$PROJECT_ROOT" ls-files)"
  patterns="$(jq -r '.customManagers[].managerFilePatterns[]' "$RENOVATE_FILE")"
  ignores="$(jq -r '(.ignorePaths // [])[]' "$RENOVATE_FILE")"
  assert_not_empty "git lists the tracked files" "$tracked"
  assert_not_empty "the custom managers carry file patterns" "$patterns"

  hidden="$(PATTERNS="$patterns" IGNORES="$ignores" perl -e '
    my @files = <STDIN>; chomp @files;
    for my $entry (split /\n/, $ENV{IGNORES}) {
      my ($pre, $mid, $post) = $entry =~ m{^(\*\*/)?([^*?\[\]{}()!+@]+?)(/\*\*)?$}
        or do { print "ignorePaths entry $entry has a form this test does not read\n"; next };
      my $re = ($pre ? "(?:.*/)?" : "") . quotemeta($mid) . ($post ? "/.+" : "");
      for my $pattern (split /\n/, $ENV{PATTERNS}) {
        (my $p = $pattern) =~ s{^/|/$}{}g;
        my ($file) = grep { $_ =~ /$p/ && ($_ =~ /^$re$/ || index($_, $entry) >= 0) } @files;
        print "ignorePaths entry $entry hides $file, which $pattern reads\n" if defined $file;
      }
    }
  ' <<<"$tracked")"

  if [ -z "$hidden" ]; then
    check_passed "no ignorePaths entry hides a file that a customManager reads"
    return
  fi
  while IFS= read -r line; do
    soft fail "$line"
  done <<<"$hidden"
}
