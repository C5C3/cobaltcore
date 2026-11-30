#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify hack/ci-govulncheck.sh, which runs govulncheck per module and
# suppresses the advisories of its allowlist:
#   - modules without findings pass, with a note per allowlisted advisory
#     that no module reports
#   - an allowlisted reachable finding is printed and passes
#   - another reachable finding fails the run after every module is scanned
#   - a finding without a called function passes
#   - a govulncheck that fails ends the run at once
#   - no argument exits 2 with the usage line
#
# The modules are directories that hold no more than a findings.json, and the
# govulncheck fake prints the one of its working directory. Each starts with
# an advisory that no finding names. The allowlisted advisory and its reason
# are read from the script. The tests need jq, and the script needs Bash 4.4,
# because set -u stops an older one at an empty array. The text report of
# govulncheck and its real JSON are not covered.
#
# Usage: bin/bats tests/unit/hack/ci_govulncheck.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SCRIPT="$PROJECT_ROOT/hack/ci-govulncheck.sh"
# An advisory no allowlist entry names, and one for the second module.
OTHER=GO-2099-0001
SECOND=GO-2099-0002
CLEAN="govulncheck: no actionable vulnerabilities (allowlisted advisories suppressed)."

# allowlist
# The entries of the allowlist, one "<advisory> <reason>" line each.
allowlist() {
  sed -n 's/^[[:space:]]*\[\(GO-[0-9-]*\)\]="\(.*\)"$/\1 \2/p' "$SCRIPT"
}

# stale_notes
# The note about each entry of the allowlist that no module reports, sorted,
# because Bash gives the keys of the allowlist in no fixed order.
stale_notes() {
  local id reason
  while read -r id reason; do
    [ -z "$id" ] ||
      echo "NOTE: allowlisted $id was not reported by any module — remove the stale ALLOWLIST entry."
  done <<<"$(allowlist)" | LC_ALL=C sort
}

# finding <advisory> [<function>]
# The JSON of a finding, in which govulncheck names the function only when
# the module calls it.
finding() {
  printf '{"osv":{"id":"%s","summary":"Summary of %s"}}\n' "$1" "$1"
  printf '{"finding":{"osv":"%s","trace":[{"module":"example.com/lib"%s}]}}\n' \
    "$1" "${2:+,\"function\":\"$2\"}"
}

# scan [<module>...]
# Runs the script from the directory of the modules, with its stderr in a
# file, because the indent of its messages counts.
scan() {
  cd "$BATS_TEST_TMPDIR" || return
  with_stubs bash "$SCRIPT" "$@" 2>"$BATS_TEST_TMPDIR/stderr"
}

setup() {
  require_tool jq
  if [ "${BASH_VERSINFO[0]}" -lt 4 ] ||
    { [ "${BASH_VERSINFO[0]}" -eq 4 ] && [ "${BASH_VERSINFO[1]}" -lt 4 ]; }; then
    skip "the script needs Bash 4.4, this is $BASH_VERSION"
  fi
  local module
  for module in internal/common api cmd; do
    mkdir -p "$BATS_TEST_TMPDIR/$module"
    echo '{"config":{"scanner_name":"govulncheck"}}
{"osv":{"id":"GO-2099-0000","summary":"Summary of an advisory without a finding"}}' \
      >"$BATS_TEST_TMPDIR/$module/findings.json"
  done
  stub_on govulncheck '-format json ./...' --exec 'printf "%s\n" "$(<"$PWD/findings.json")"'
}

@test "modules without findings pass with the note about the stale entry" {
  run scan internal/common api
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it names each module and its verdict" \
    "Scanning internal/common module...
Scanning api module...
$CLEAN" "$output"
  assert_eq "it notes every entry of the allowlist on stderr" "$(stale_notes)" \
    "$(LC_ALL=C sort "$BATS_TEST_TMPDIR/stderr")"
  assert_eq "it ran govulncheck in JSON mode once per module" \
    "-format json ./...
-format json ./..." "$(stub_calls govulncheck)"
}

@test "an allowlisted reachable finding is suppressed" {
  local id reason
  read -r id reason <<<"$(allowlist)"
  # An entry goes once its advisory has a fix, so one day none is left.
  [ -n "$id" ] || skip "the allowlist is empty"
  finding "$id" Decode >>"$BATS_TEST_TMPDIR/internal/common/findings.json"
  run scan internal/common api
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it prints the advisory with its reason and its summary" \
    "Scanning internal/common module...
  ALLOWLISTED $id: $reason
    (Summary of $id)
Scanning api module...
$CLEAN" "$output"
  assert_not_contains "the entry is not stale" "$(cat "$BATS_TEST_TMPDIR/stderr")" "allowlisted $id "
}

@test "another reachable finding fails the run after the next module is scanned" {
  # Two functions of one advisory make two findings. The last module is
  # clean, which does not clear the run.
  {
    finding "$OTHER" Decode
    finding "$OTHER" Unmarshal
  } >>"$BATS_TEST_TMPDIR/internal/common/findings.json"
  finding "$SECOND" Encode >>"$BATS_TEST_TMPDIR/api/findings.json"
  run scan internal/common api cmd
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it scans every module and does not call them clean" \
    "Scanning internal/common module...
Scanning api module...
Scanning cmd module..." "$output"
  assert_eq "it prints each advisory once and the verdict on stderr" \
    "  VULNERABLE $OTHER: Summary of $OTHER
    More info: https://pkg.go.dev/vuln/$OTHER
  VULNERABLE $SECOND: Summary of $SECOND
    More info: https://pkg.go.dev/vuln/$SECOND
govulncheck: reachable, non-allowlisted vulnerabilities found." \
    "$(grep -v '^NOTE: ' "$BATS_TEST_TMPDIR/stderr")"
}

@test "a finding without a called function passes" {
  finding "$OTHER" >>"$BATS_TEST_TMPDIR/internal/common/findings.json"
  run scan internal/common
  assert_eq "the script exits 0" 0 "$status"
  assert_eq "it calls the module clean" "Scanning internal/common module...
$CLEAN" "$output"
  assert_eq "it prints nothing but the note about the stale entry on stderr" \
    "$(stale_notes)" "$(LC_ALL=C sort "$BATS_TEST_TMPDIR/stderr")"
}

@test "a govulncheck that fails ends the run at once" {
  stub_on govulncheck '*' --rc 1 --err 'the stub cannot load the packages' --times 1
  run scan internal/common api
  assert_eq "the script exits 1" 1 "$status"
  assert_eq "it scans no other module" "Scanning internal/common module..." "$output"
  assert_eq "it names the module and passes the error on" \
    "  ERROR: govulncheck failed to run in internal/common:
the stub cannot load the packages" "$(cat "$BATS_TEST_TMPDIR/stderr")"
}

@test "no argument exits 2 with the usage line" {
  run scan
  assert_eq "the script exits 2" 2 "$status"
  assert_eq "the usage line goes to stderr" \
    "usage: $SCRIPT <module-dir> [<module-dir> ...]" "$(cat "$BATS_TEST_TMPDIR/stderr")"
  assert_eq "it scans nothing" "" "$output$(stub_calls govulncheck)"
}
