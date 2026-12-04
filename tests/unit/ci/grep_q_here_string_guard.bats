#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify no tracked shell file ends a pipe under `set -o pipefail` in a
# reader that stops before its writer is done: `head`, `grep -q` or
# `grep -m`, a `sed` script that runs `q`, an `awk` program that runs
# `exit`. The rule is to read to the end: a here-string, `sed -n '1,Np'`,
# `grep … >/dev/null`, an awk rule that skips the rest with `next`
# (docs/contributing/shell-unit-tests.md#pipes-under-pipefail).
#
# Such a reader leaves its writer writing into a pipe nobody reads. The
# writer dies of SIGPIPE (status 141), or reports "write error: Broken
# pipe" where the signal is ignored (as on the GitHub Actions runner), and
# pipefail turns the pipeline that found what it looked for into a failed
# one. Whether that happens depends on timing: `printf '%s\n' "$var" |
# grep -q …` flaked test-shell on a 33 KB docs section whose heading sits
# in the first 4 KB, and an awk `exit` behind a printf exited 141 in 2 of
# 3,000 runs. `grep -q … <<<"$var"` has no writer process to lose the race.
#
# Two detectors: offending_lines rejects the printf/echo of a variable piped
# into grep -q in every tracked file, early_exit_lines every reader of the
# class in the files that run under pipefail. A statement right below the
# comment line "# early-exit reader: <reason>" is spared; the reason is a
# writer that never ends, such as `tr -dc … </dev/urandom | head -c 32`.
#
# Usage: bin/bats tests/unit/ci/grep_q_here_string_guard.bats

load '../../lib/bats/common'

SELF="tests/unit/ci/$(basename "$BATS_TEST_FILENAME")"

# A printf/echo of a quoted expansion piped into a grep whose flags include
# q. Comment lines are dropped separately, so prose may still quote the shape.
PIPE_INTO_GREP_Q='(printf|echo)[^|]*"\$[^"]*"[[:space:]]*\|[[:space:]]*grep([[:space:]]+-[[:alpha:]]+)*[[:space:]]+-[[:alpha:]]*q[[:alpha:]]*([[:space:]]|$)'

# Print path:line:content for every non-comment line matching the shape.
# Reads the file list (NUL-separated) from stdin.
offending_lines() {
  xargs -0 grep -nHE -- "$PIPE_INTO_GREP_Q" 2>/dev/null \
    | grep -vE '^[^:]+:[0-9]+:[[:space:]]*#' || true
}

# A set command that turns pipefail on: set -o pipefail, set -euo pipefail,
# set -Eeuo pipefail, set -e -o pipefail.
PIPEFAIL_SET='^[[:space:]]*set([[:space:]]+-[[:alpha:]]+)*[[:space:]]+-[[:alpha:]]*o[[:space:]]+pipefail'

# early_exit_lines
# Reads NUL-separated paths on stdin and prints "<path>:<line>:<reader>" for
# each pipe into a reader that can stop before its writer is done: head, grep
# with q or m in a short option, a sed script with a q command, or an awk
# program with exit outside its END blocks. <line> is the line on which the
# pipeline of the reader starts. Only a file that can see the status of such a
# writer is read: one that turns pipefail on with set, a *.bash file, and a
# file below a lib/ directory, which a script under pipefail sources.
#
# A statement joins the next line when its line ends in a backslash or in a
# single |, or while one of its quotes is open, so an awk program that spans
# lines is read as a whole. A comment line is skipped, and the body of a
# here-document is read line by line. A pipe inside a quoted string counts,
# for the code that bash -c runs. A statement right below the comment line
# "# early-exit reader: <reason>" is spared.
early_exit_lines() {
  local f program
  read -r -d '' program <<'AWK' || true
# next_word <text>: the first shell word of the text. Sets WORD (as written),
# VALUE (without its quotes) and REST (the text after it).
function next_word(s,    i, n, c, q, raw, val) {
  sub(/^[[:space:]]+/, "", s)
  n = length(s); raw = ""; val = ""; q = ""
  for (i = 1; i <= n; i++) {
    c = substr(s, i, 1)
    if (q == "'") { raw = raw c; if (c == "'") q = ""; else val = val c; continue }
    if (q == "\"") {
      raw = raw c
      if (c == "\\" && i < n) { i++; c = substr(s, i, 1); raw = raw c; val = val c; continue }
      if (c == "\"") q = ""; else val = val c
      continue
    }
    if (c ~ /[[:space:]|;&()<>]/) break
    raw = raw c
    if (c == "'" || c == "\"") { q = c; continue }
    if (c == "\\" && i < n) { i++; c = substr(s, i, 1); raw = raw c; val = val c; continue }
    val = val c
  }
  WORD = raw; VALUE = val; REST = substr(s, i)
  return raw != ""
}

# grep with q or m in one of its leading short options.
function grep_stops(s,    w) {
  while (next_word(s)) {
    w = WORD; s = REST
    if (w !~ /^-/ || w == "--") return 0
    if (w ~ /^-[[:alnum:]]+$/ && w ~ /[qm]/) return 1
    if (w ~ /^-[ABCef]$/) { if (!next_word(s)) return 0; s = REST }
  }
  return 0
}

function quits(script) {
  return script ~ /(^|[;{}\/0-9])q([;}[:space:]0-9]|$)/
}

# sed whose script holds a q command.
function sed_quits(s,    w) {
  while (next_word(s)) {
    w = WORD; s = REST
    if (w == "-e") {
      if (!next_word(s)) return 0
      s = REST
      if (quits(VALUE)) return 1
      continue
    }
    if (w ~ /^-/) continue
    return quits(VALUE)
  }
  return 0
}

# awk whose program holds exit outside its END blocks.
function awk_exits(s,    w, prog, i, e, c, depth) {
  prog = ""
  while (next_word(s)) {
    w = WORD; s = REST
    if (w == "-f") return 0
    if (w == "-v" || w == "-F") { if (!next_word(s)) return 0; s = REST; continue }
    if (w ~ /^-/) continue
    prog = VALUE
    break
  }
  while (match(prog, /(^|[^[:alnum:]_])END[[:space:]]*[{]/)) {
    e = (substr(prog, RSTART, 3) == "END") ? RSTART : RSTART + 1
    depth = 0
    for (i = RSTART + RLENGTH - 1; i <= length(prog); i++) {
      c = substr(prog, i, 1)
      if (c == "{") depth++
      else if (c == "}") { depth--; if (depth == 0) break }
    }
    prog = substr(prog, 1, e - 1) substr(prog, i + 1)
  }
  return prog ~ /(^|[^[:alnum:]_])exit([^[:alnum:]_]|$)/
}

# pipeline_start <text> <position of a pipe>: the position where the pipeline
# that the pipe belongs to starts. Walks back over quoted words to the first
# separator: a newline that does not continue the line, ;, &&, ||, (, {, a
# backtick, or the opening quote of the string the pipe is in.
function pipeline_start(s, p,    i, c, q, nxt, prev, k) {
  q = ""
  for (i = p - 1; i >= 1; i--) {
    c = substr(s, i, 1)
    prev = (i > 1) ? substr(s, i - 1, 1) : ""
    if (q != "") {
      if (c == q && !(q == "\"" && prev == "\\")) q = ""
      continue
    }
    if (prev == "\\" && c != "\n") { i--; continue }
    if (c == "'" || c == "\"") {
      nxt = substr(s, i + 1, 1)
      if (nxt == "" || nxt ~ /[[:space:])|;&<>"']/ || prev !~ /^$|[[:space:]=(]/) { q = c; continue }
      return i + 1
    }
    if (c == "\n") {
      for (k = i - 1; k >= 1 && substr(s, k, 1) ~ /[ \t]/; k--) ;
      if (k >= 1 && substr(s, k, 1) ~ /[|\\]/) continue
      return i + 1
    }
    if (c ~ /[;({`]/) return i + 1
    if (c == "&" && prev == "&") return i + 1
    if (c == "|" && prev == "|") return i + 1
  }
  return 1
}

# Prints each reader of the statement that stops early, at the line where
# its pipeline starts, once per line.
function readers(s, line0,    rest, off, pre, tok, word, after, r, at, seen, head_text) {
  rest = s; off = 0
  while (match(rest, /[|][&]?[[:space:]\\]*[[:alpha:]]+/)) {
    at = off + RSTART
    pre = (at > 1) ? substr(s, at - 1, 1) : ""
    tok = substr(rest, RSTART, RLENGTH)
    after = substr(rest, RSTART + RLENGTH)
    off += RSTART + RLENGTH - 1
    rest = after
    if (pre == "|" || after ~ /^[[:alnum:]_.-]/) continue
    word = tok
    sub(/^[|][&]?[[:space:]\\]*/, "", word)
    gsub(/\\\n/, " ", after)
    r = ""
    if (word == "head") r = "head"
    else if (word == "grep" && grep_stops(after)) r = "grep"
    else if (word == "sed" && sed_quits(after)) r = "sed"
    else if (word == "awk" && awk_exits(after)) r = "awk"
    if (r == "") continue
    head_text = substr(s, 1, pipeline_start(s, at) - 1)
    at = line0 + gsub(/\n/, "\n", head_text)
    if (!((at) in seen)) { seen[at] = 1; print file ":" at ":" r }
  }
}

# scan <line>: follows the quotes of a line of code into QS, and sets HD to
# the delimiter of a here-document that the line opens.
function scan(line,    i, n, c, rest) {
  n = length(line)
  for (i = 1; i <= n; i++) {
    c = substr(line, i, 1)
    if (QS == "'") { if (c == "'") QS = ""; continue }
    if (QS != "") { if (c == "\\") i++; else if (c == substr(QS, length(QS))) QS = ""; continue }
    if (c == "\\") { i++; continue }
    if (c == "'") { QS = (i > 1 && substr(line, i - 1, 1) == "$") ? "$'" : "'"; continue }
    if (c == "\"") { QS = "\""; continue }
    if (c == "#" && (i == 1 || substr(line, i - 1, 1) ~ /[[:space:];]/)) return
    if (substr(line, i, 3) == "<<<") { i += 2; continue }
    if (substr(line, i, 2) == "<<") {
      rest = substr(line, i + 2)
      HDTAB = (substr(rest, 1, 1) == "-")
      if (HDTAB) rest = substr(rest, 2)
      sub(/^[[:space:]]*/, "", rest)
      if (match(rest, /^['"]?[A-Za-z_][A-Za-z0-9_]*/)) {
        HD = substr(rest, RSTART, RLENGTH)
        gsub(/['"]/, "", HD)
      }
      i++
    }
  }
}

function flush() {
  if (stmt != "" && !spared) readers(stmt, start)
  stmt = ""; QS = ""
}

FNR == 1 { flush(); file = FILENAME; marked = 0; body = ""; HD = "" }
{
  if (body != "") {
    t = $0
    if (bodytab) sub(/^\t+/, "", t)
    if (t == body) { flush(); body = ""; next }
  }
  if (stmt == "") {
    if ($0 ~ /^[[:space:]]*#/) {
      marked = ($0 ~ /^[[:space:]]*# early-exit reader: /)
      next
    }
    start = FNR; spared = marked; marked = 0
    stmt = $0
  } else {
    stmt = stmt "\n" $0
  }
  if (body == "") scan($0)
  if (HD != "") { flush(); body = HD; bodytab = HDTAB; HD = ""; next }
  if (QS == "" && $0 !~ /\\$/ && $0 !~ /(^|[^|])[|][[:space:]]*$/) flush()
}
END { flush() }
AWK
  local -a always=() maybe=()
  while IFS= read -r -d '' f; do
    case "$f" in
      *.bash | lib/* | */lib/*) always+=("$f") ;;
      *) maybe+=("$f") ;;
    esac
  done
  # The *.bash and lib/ files come first, then those that one grep finds a set
  # line in. The length checks keep Bash 3.2 under set -u from failing on an
  # empty array; --null is the spelling GNU and BSD grep share.
  {
    if ((${#always[@]} > 0)); then printf '%s\0' "${always[@]}"; fi
    if ((${#maybe[@]} > 0)); then
      printf '%s\0' "${maybe[@]}" | xargs -0 grep -lE --null -- "$PIPEFAIL_SET" 2>/dev/null || true
    fi
  } | xargs -0 awk "$program"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

# The detector has to catch the flaky spellings and let the here-string
# through, or the repo-wide scan below passes vacuously.
@test "the detector flags variable pipes into grep -q and spares here-strings" {
  local tmp
  tmp="$(mktemp "$BATS_TEST_TMPDIR/shapes.XXXXXX")"
  # shellcheck disable=SC2016 # literal shell source, not expanded here
  printf '%s\n' \
    'if printf '\''%s\n'\'' "$section" | grep -qE '\''^### x'\''; then' \
    'echo "${list}" | grep -Fxq -- "$1" || return 1' \
    'if printf '\''%s'\'' "$raw" | grep -E -q y; then' \
    'if grep -qE '\''^### x'\'' <<<"$section"; then' \
    '# prose may quote: printf "$x" | grep -q y' \
    'printf '\''%s\n'\'' "$block" | grep -E '\''^ *paths:'\'' | sed '\''s/^/  /'\''' \
    >"$tmp"

  local hits
  hits="$(printf '%s\0' "$tmp" | offending_lines | cut -d: -f2 | tr '\n' ' ')"
  rm -f "$tmp"

  assert_eq "flags exactly the three racy lines" "1 2 3 " "$hits"
}

@test "no tracked shell script pipes a variable into grep -q" {
  if ! git -C "$PROJECT_ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    skip "not a git checkout (1 check skipped)"
  fi

  local found
  found="$(cd "$PROJECT_ROOT" \
    && git ls-files -z -- '*.sh' '*.bats' ':!'"$SELF" | offending_lines)"

  if [[ -z "$found" ]]; then
    check_passed "no printf/echo \"\$var\" | grep -q pipelines"
  else
    while IFS= read -r line; do
      echo "    $line"
    done <<<"$found"
    fail "variable piped into grep -q (use: grep -q PATTERN <<<\"\$var\")"
  fi
}

# The second detector has to catch each reader that stops early, at the line
# its pipeline starts on, and spare each form that reads to the end, or the
# repo-wide scan below passes vacuously. The reader below a here-document
# and the awk program after it are found only when the body ends at its
# terminator; the body and the terminator of the <<- document start with a
# tab.
@test "the early-exit detector flags readers that stop early and spares those that read to the end" {
  cd "$BATS_TEST_TMPDIR"
  # shellcheck disable=SC2016 # literal shell source, not expanded here
  cat >early.sh <<'EOF'
set -o pipefail
x="$(cmd | head -n 1)"
cmd | grep -qx "$n"
cmd | grep -m1 x
cmd \
  | head -1
cmd |
  head -1
cmd | awk '/x/ { print; exit }'
cmd | awk '
  /a/ { n++ }
  /b/ { exit }
  END { print n }
'
cmd | sed -n '/x/{p;q;}'
printf '%s\n' "$1" | awk -v k=x '
  $0 ~ k { gsub(/^["'\''"]/, ""); print; exit }
'
head -n 1 file
head -n 1 <<<"$v"
cmd | sed -n 1p
cmd | grep x >/dev/null
cmd | awk 'END { if (!n) exit 1 }'
a || head -n 1 file
# cmd | head -1
# early-exit reader: the writer never ends
cmd | head -1
cat <<-BODY
	cmd | head -1
	BODY
kubectl exec pod -- bash -s <<'SCRIPT'
cmd | head -1
SCRIPT
cmd | awk '
  /b/ { exit }
'
bash -c "cmd | grep -q x"
EOF
  # The Bash 3.2 check of tests/unit/lib/native_form.bats rejects the pipe
  # of stdout and stderr as text in a native file, so line 38 is printed.
  printf 'cmd |%s head -1\n' '&' >>early.sh
  cat >>early.sh <<'EOF'
cmd | sed -e '/x/q'
cmd | sed 5q
EOF

  local hits
  hits="$(printf '%s\0' early.sh | early_exit_lines | cut -d: -f2,3 | tr '\n' ' ')"
  assert_eq "flags exactly the sixteen readers that stop early, each at its first line" \
    "2:head 3:grep 4:grep 5:head 7:head 9:awk 10:awk 15:sed 16:awk 29:head 32:head 34:awk 37:grep 38:head 39:sed 40:sed " "$hits"

  printf '%s\n' 'cmd | head -n 1' >plain.sh
  mkdir lib
  cp plain.sh lib/plain.sh
  assert_eq "a file without pipefail is not read" "" "$(printf '%s\0' plain.sh | early_exit_lines)"
  assert_eq "a file below a lib/ directory is read without pipefail" \
    "lib/plain.sh:1:head" "$(printf '%s\0' lib/plain.sh | early_exit_lines)"

  printf '%s\n' 'set -euo pipefail' 'cmd | head -n 1' >euo.sh
  printf '%s\n' 'set -Eeuo pipefail' 'cmd | head -n 1' >eeuo.sh
  printf '%s\n' 'set -e -o pipefail' 'cmd | head -n 1' >split.sh
  printf '%s\n' 'setup() {' '  set -o pipefail' '}' 'cmd | head -n 1' >indented.bats
  cp plain.sh helper.bash
  mkdir -p tests/lib
  cp plain.sh tests/lib/plain.sh
  assert_eq "each set line that turns pipefail on, a *.bash file and a nested lib/ file are read" \
    "eeuo.sh:2:head euo.sh:2:head helper.bash:1:head indented.bats:4:head split.sh:2:head tests/lib/plain.sh:1:head " \
    "$(printf '%s\0' euo.sh eeuo.sh split.sh indented.bats helper.bash tests/lib/plain.sh | early_exit_lines | LC_ALL=C sort | tr '\n' ' ')"
}

@test "no tracked shell file under pipefail ends a pipe in a reader that stops early" {
  if ! git -C "$PROJECT_ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    skip "not a git checkout (1 check skipped)"
  fi

  local found
  found="$(cd "$PROJECT_ROOT" \
    && git ls-files -z -- '*.sh' '*.bash' '*.bats' ':!'"$SELF" | early_exit_lines)"

  if [[ -z "$found" ]]; then
    check_passed "no reader that stops early under pipefail"
  else
    local hit path line
    while IFS= read -r hit; do
      path="${hit%%:*}"
      line="${hit#*:}"
      line="${line%%:*}"
      echo "    $hit: $(sed -n "${line}p" "$PROJECT_ROOT/$path")"
    done <<<"$found"
    fail "reader that stops early under pipefail (read to the end: docs/contributing/shell-unit-tests.md#pipes-under-pipefail)"
  fi
}
