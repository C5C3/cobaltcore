#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify audit-skills.sh, the audit of the check-skills skill:
#   - two valid skills pass, and Q10 is skipped outside a git checkout
#   - a copy of the audit outside .claude/skills finds no skill and fails
#   - a finding of Q1 to Q8 is a [FAIL] line and exit status 1
#   - a line that ends in "# audit-skills: allow" passes Q4 and Q5, and a
#     write operation that is only a grep argument passes Q5
#   - Q9 and Q10 only inform, and so does a missing shellcheck
#
# The audit cds to the directory four levels above itself, so setup copies it
# into a tree that is no git checkout. Its own skill, check-skills, is one of
# the two skills there, and demo, which most tests change, is the other. Both
# have a description of 1,024 characters, the longest one Q1 accepts. The fake
# of shellcheck finds nothing, and the fake of git knows no repository. The
# audit only parses the scripts of demo and never runs them.
#
# The audit needs python3 to parse a .py file. Its second syntax check with a
# /bin/bash older than 4, which only macOS has, and its search for a variable
# piped into grep -q are not checked.
#
# Usage: bin/bats tests/unit/ci/check_skills_audit.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

AUDIT=".claude/skills/check-skills/scripts/audit-skills.sh"
DEMO=".claude/skills/demo/SKILL.md"
DEMO_SCRIPTS=".claude/skills/demo/scripts"
CATALOGUE="docs/contributing/claude-skills.md"

# Behind "Use when ", these 1,015 characters make a description of 1,024.
printf -v ZEROS '%01015d' 0

setup() {
  require_tool python3
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/${AUDIT%/*}" "$TREE/$DEMO_SCRIPTS" "$TREE/${CATALOGUE%/*}"
  cp "$PROJECT_ROOT/$AUDIT" "$TREE/$AUDIT"
  # shellcheck disable=SC2016 # Markdown code spans, not expansions
  write_skill check-skills 'Run `audit-skills.sh` and `make lint`, then see [[demo]].'
  write_skill demo
  echo 'lint:' >"$TREE/Makefile"
  stub_on shellcheck '*'
  stub_on git '*' --rc 128
}

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

# write_skill <name> [<line>...]: write a valid SKILL.md whose first <line> is
# line 7, and its entry in the catalogue.
write_skill() {
  local file=".claude/skills/$1/SKILL.md"
  mkdir -p "$TREE/${file%/*}"
  printf '%s\n' --- "name: $1" 'description: >-' '  Use when' "  $ZEROS" --- "${@:2}" >"$TREE/$file"
  echo "- $file" >>"$TREE/$CATALOGUE"
}

# write_script <name> <line>...: write a script of demo with the SPDX pair,
# whose first <line> is line 4, and name it in demo's SKILL.md.
write_script() {
  printf '%s\n' '#!/usr/bin/env bash' '# SPDX-FileCopyrightText: SAP SE' \
    '# SPDX-License-Identifier: Apache-2.0' "${@:2}" >"$TREE/$DEMO_SCRIPTS/$1"
  echo "$1" >>"$TREE/$DEMO"
}

# run_audit: the audit of the tree with the fakes.
run_audit() {
  run with_stubs bash "$TREE/$AUDIT"
}

# assert_reported <description> <line>: the last run printed this whole line.
assert_reported() {
  assert_contains "$1" $'\n'"$output"$'\n' $'\n'"$2"$'\n'
}

# assert_clean: the last run exited 0 without a [FAIL] line, and its last line
# is the verdict.
assert_clean() {
  assert_eq "the audit exits 0" 0 "$status"
  assert_not_contains "nothing fails" "$output" "[FAIL]"
  assert_eq "the last line is the verdict" "[PASS] no skill-suite findings" \
    "${lines[${#lines[@]}-1]}"
}

# assert_findings <finding>...: the audit of the tree exits 1, its [FAIL]
# lines are these findings in this order, and its last line counts them.
assert_findings() {
  run_audit
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it reports these findings and no other" \
    "$(printf '[FAIL] %s\n' "$@" "$# skill-suite finding(s)")" \
    "$(grep '^\[FAIL\]' <<<"$output")"
}

# assert_q1_finding <text> <finding>...: demo with <text> as its SKILL.md,
# without one when <text> is empty, has these findings and no other.
assert_q1_finding() {
  if [ -n "$1" ]; then
    printf '%s\n' "$1" >"$TREE/$DEMO"
  else
    rm "$TREE/$DEMO"
  fi
  assert_findings "${@:2}"
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

@test "two valid skills pass, and Q10 is skipped outside a git checkout" {
  run_audit
  assert_reported "both skills are found" "[INFO] skills: check-skills demo"
  assert_reported "Q1 accepts the longest description" \
    "[PASS] demo: frontmatter ok (description 1024 chars)"
  assert_reported "Q7 found the target in the Makefile" "[PASS] all 1 quoted make target(s) exist"
  assert_reported "Q10 is skipped" "[INFO] not a git checkout — Q10 skipped"
  assert_clean
}

@test "a copy of the audit outside .claude/skills finds no skill and fails" {
  mv "$TREE/.claude" "$TREE/plugin"
  run with_stubs bash "$TREE/plugin/${AUDIT#.claude/}"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "it reports only this" "[FAIL] no skill directories under .claude/skills/" "$output"
}

bats_test_function --description "Q1 fails a skill without a SKILL.md" -- \
  assert_q1_finding '' "demo: no SKILL.md"
bats_test_function --description "Q1 fails a SKILL.md without frontmatter" -- \
  assert_q1_finding '# Demo' \
  "$DEMO:1: does not open with YAML frontmatter (the suite starts SKILL.md directly with ---, no header comment)"
bats_test_function --description "Q1 fails a name that is not the directory, here with characters it may not have" -- \
  assert_q1_finding $'---\nname: Demo_1\ndescription: Use when testing.\n---' \
  "$DEMO: name 'Demo_1' does not match the directory 'demo'" \
  "$DEMO: name 'Demo_1' must be 1–64 lowercase letters, digits, or hyphens"
bats_test_function --description "Q1 fails an empty description" -- \
  assert_q1_finding $'---\nname: demo\ndescription:\n---' \
  "$DEMO: empty description — it is the only text Claude matches a prompt against"
bats_test_function --description "Q1 fails a description of 1025 characters" -- \
  assert_q1_finding $'---\nname: demo\ndescription: Use when '"${ZEROS}0"$'\n---' \
  "$DEMO: description is 1025 characters (limit 1024)"
bats_test_function --description "Q1 fails a description that names no trigger" -- \
  assert_q1_finding $'---\nname: demo\ndescription: Checks a demo.\n---' \
  "$DEMO: description names no trigger ('Use when …')"

@test "Q2 fails a SKILL.md of 501 lines and passes one of 500" {
  # Each 0 becomes one line behind the 6 or 7 lines the files have.
  printf '%0495d' 0 | tr 0 '\n' >>"$TREE/$DEMO"
  printf '%0493d' 0 | tr 0 '\n' >>"$TREE/.claude/skills/check-skills/SKILL.md"
  assert_findings \
    "$DEMO: 501 lines — move reference sections into .claude/skills/demo/references/ and link them"
  assert_reported "500 lines pass" "[PASS] check-skills: 500 lines"
}

@test "Q3 fails an orphan script, an unlinked reference and a script that does not exist" {
  write_script used.sh 'echo used'
  write_script orphan.sh 'echo unused'
  mkdir "$TREE/.claude/skills/demo/references"
  : >"$TREE/.claude/skills/demo/references/linked.md"
  : >"$TREE/.claude/skills/demo/references/unlinked.md"
  # The lines 7 to 9 of the SKILL.md replace the names that write_script added.
  # A link needs the directory, so line 8 links only one of the references.
  write_skill demo 'used.sh' 'references/linked.md, unlinked.md' "$DEMO_SCRIPTS/gone.sh"
  assert_findings \
    "$DEMO_SCRIPTS/orphan.sh: never mentioned by $DEMO, a sibling script, or a reference — dead file?" \
    ".claude/skills/demo/references/unlinked.md: not linked from $DEMO — Claude only reads a reference the SKILL.md points to" \
    "$DEMO:9: names $DEMO_SCRIPTS/gone.sh, which does not exist"
}

@test "Q4 fails a script with half of the SPDX pair, unparsable Bash and Python, a shellcheck finding and a Bash 4 construct" {
  # The Bash 4 builtin is put together here, because no test file may hold it.
  write_script bash4.sh 'echo "line 4"' "map""file -t lines <list"
  write_script invalid.py 'print('
  write_script invalid.sh 'if true; then'
  write_script lint.sh 'echo "linted"'
  write_script nocopyright.sh
  echo '# SPDX-License-Identifier: Apache-2.0' >"$TREE/$DEMO_SCRIPTS/nocopyright.sh"
  write_script nolicence.sh
  echo '# SPDX-FileCopyrightText: SAP SE' >"$TREE/$DEMO_SCRIPTS/nolicence.sh"
  stub_on shellcheck "-S warning $DEMO_SCRIPTS/lint.sh" --rc 1
  assert_findings \
    "$DEMO_SCRIPTS/bash4.sh: Bash 4+/GNU-only construct(s): 5 " \
    "$DEMO_SCRIPTS/invalid.py: python3 cannot parse it" \
    "$DEMO_SCRIPTS/invalid.sh: bash -n reports a syntax error" \
    "$DEMO_SCRIPTS/lint.sh: shellcheck -S warning reports findings (run it for details)" \
    "$DEMO_SCRIPTS/nocopyright.sh: missing the SPDX-FileCopyrightText / SPDX-License-Identifier pair" \
    "$DEMO_SCRIPTS/nolicence.sh: missing the SPDX-FileCopyrightText / SPDX-License-Identifier pair"
  assert_reported "the audit itself passes Q4" "[PASS] $AUDIT"
}

@test "Q4 and Q5 pass lines that end in # audit-skills: allow" {
  write_script allowed.sh "map""file -t lines <list # audit-skills: allow" \
    'git add list # audit-skills: allow'
  run_audit
  assert_reported "Q4 passes the script" "[PASS] $DEMO_SCRIPTS/allowed.sh"
  assert_reported "Q5 passes it too" "[PASS] no script carries a write operation"
  assert_clean
}

@test "Q5 fails a write operation at the start of a line" {
  write_script write.sh 'echo "line 4"' 'kubectl apply -f demo.yaml'
  assert_findings \
    "$DEMO_SCRIPTS/write.sh: write operation(s) on line(s) 5 — skill scripts are read-only"
}

@test "Q5 passes the words of a write operation as an argument of grep" {
  write_script read.sh "grep -n 'kubectl apply -f demo.yaml' list"
  run_audit
  assert_reported "Q4 saw the script" "[PASS] $DEMO_SCRIPTS/read.sh"
  assert_reported "Q5 passes it" "[PASS] no script carries a write operation"
  assert_clean
}

@test "Q6 fails a cross-reference to a skill that does not exist" {
  # The reference in code describes the syntax and names no skill. The one
  # that fails is a part of the name of a skill.
  # shellcheck disable=SC2016 # a Markdown code span, not an expansion
  write_skill demo 'See [[check-skills]] and [[check]], written as `[[skill]]`.'
  assert_findings "$DEMO:7: [[check]] names no skill under .claude/skills/"
}

@test "Q7 fails a make target that the Makefile does not define" {
  # The one that fails is a part of the name of a target.
  # shellcheck disable=SC2016 # Markdown code spans, not expansions
  write_skill demo 'Run `make lint` and `make lin`.'
  assert_findings "$DEMO: quotes 'make lin', which the Makefile does not define"
}

@test "Q8 fails a skill the catalogue leaves out and an entry without a skill" {
  # A name without a link is no entry.
  printf '%s\n' check-skills "$DEMO" .claude/skills/gone/SKILL.md >"$TREE/$CATALOGUE"
  assert_findings \
    "$CATALOGUE: no catalogue entry links .claude/skills/check-skills/SKILL.md" \
    "$CATALOGUE: links .claude/skills/gone/SKILL.md, which does not exist"
}

@test "Q8 fails without the catalogue" {
  rm "$TREE/$CATALOGUE"
  assert_findings "$CATALOGUE missing"
}

@test "Q9 reports a path that does not exist and Q10 the commits to the named ones, and both pass" {
  # shellcheck disable=SC2016 # Markdown code spans, not expansions
  write_skill demo 'Read `docs/gone.md` and `'"$CATALOGUE"'`.'
  write_skill pathless
  stub_on git 'rev-parse --git-dir'
  stub_on git 'log -1 --format=%H -- .claude/skills/*' --out 0abc
  stub_on git 'log -1 --format=%H -- .claude/skills/check-skills'
  stub_on git "rev-list --count 0abc..HEAD -- $CATALOGUE" --out 3
  stub_on git 'log -1 --format=%cs 0abc' --out 2026-01-02
  run_audit
  assert_reported "Q9 names the missing path" \
    "[INFO] $DEMO: names docs/gone.md, which does not exist at HEAD (stale, or an example?)"
  assert_reported "Q9 counts it" "[INFO] 1 unresolved path mention(s)"
  assert_reported "Q10 has no baseline for a skill without a commit" \
    "[INFO] check-skills: not committed yet — no baseline"
  assert_reported "Q10 counts the commits to the path that exists" \
    "[INFO] demo: 3 commit(s) to its 1 named path(s) since 2026-01-02"
  assert_reported "Q10 has nothing to count for a skill without a path" \
    "[INFO] pathless: names no existing repository path"
  assert_eq "Q10 has one line for each skill" 3 \
    "$(sed -n '/^=== Q10/,$p' <<<"$output" | grep -c '^\[INFO\]')"
  assert_clean
}

@test "a PATH without shellcheck skips the lint and passes" {
  local tool tools="$BATS_TEST_TMPDIR/tools"
  mkdir "$tools"
  for tool in awk basename bash cut dirname grep head ls sed sort tr wc; do
    ln -s "$(command -v "$tool")" "$tools/$tool"
  done
  run env PATH="$tools" bash "$TREE/$AUDIT"
  assert_reported "the lint is skipped" \
    "[INFO] shellcheck not on PATH — the lint half of Q4 is skipped"
  assert_reported "the rest of Q4 passes the script" "[PASS] $AUDIT"
  assert_clean
}
