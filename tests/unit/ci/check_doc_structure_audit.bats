#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the check-doc-structure audit on fixtures: the checks T1 to T6 of
# doc_structure.py through audit-doc-structure.sh, the docs build that --full
# chains, the run without python3, the exit status and the summary.
#
# The audit and doc_structure.py work on the directory four levels above
# themselves, so setup copies both into a temporary tree with a consistent
# docs/: the page index links to a heading of the page guide, the nav in
# config.ts lists index, and sidebar.ts lists guide. A test of a finding
# changes the tree and compares every [FAIL] line of the run, the summary
# included. A fake npm stands in for the docs build.
#
# The audit needs python3, and without it every test is skipped. The test of
# a run without python3 gives the audit a PATH that holds dirname alone. Left
# out are the real docs build and the rules for headings with punctuation,
# explicit {#id} anchors, HTML ids and pages without a quadrant.
#
# Usage: bin/bats tests/unit/ci/check_doc_structure_audit.bats

load '../../lib/bats/common'
load '../../lib/bats/stubs'

SKILL_DIR=".claude/skills/check-doc-structure/scripts"
AUDIT="$SKILL_DIR/audit-doc-structure.sh"

# write_page <name> [<line>...]: docs/<name>.md with a frontmatter, a heading
# in line 6 and the lines after it.
write_page() {
  local name="$1"
  shift
  printf '%s\n' '---' "title: $name" 'quadrant: how-to' '---' '' "# $name" "$@" >"$DOCS/$name.md"
}

setup() {
  require_tool python3
  TREE="$BATS_TEST_TMPDIR/tree"
  DOCS="$TREE/docs"
  mkdir -p "$TREE/$SKILL_DIR" "$DOCS/.vitepress"
  cp "$PROJECT_ROOT/$AUDIT" "$PROJECT_ROOT/$SKILL_DIR/doc_structure.py" "$TREE/$SKILL_DIR/"
  echo "nav: [{ text: 'Home', link: '/' }]," >"$DOCS/.vitepress/config.ts"
  echo "{ text: 'Guide', link: '/guide' }," >"$DOCS/.vitepress/sidebar.ts"
  write_page index '[Steps](./guide.md#steps)'
  write_page guide '## Steps'
}

@test "a consistent tree passes every check and exits 0" {
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "each check passes" \
    "[PASS] all 2 page(s) carry a frontmatter title
[PASS] every page has one H1 and a gap-free heading hierarchy
[PASS] all 1 docs link(s) and their anchors resolve
[PASS] all 2 sidebar/nav link(s) resolve
[PASS] no orphan pages
[PASS] no bare angle-bracket placeholder in prose
[PASS] no doc-structure findings" "$(grep '^\[PASS\]' <<<"$output")"
  assert_eq "there is no finding" "" "$(grep '^\[FAIL\]' <<<"$output")"
  assert_not_contains "it does not go on to the docs build" "$output" "npm run docs:build"
}

@test "T1 fails on a page without frontmatter" {
  printf '%s\n' '# guide' '## Steps' >"$DOCS/guide.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the page is the only finding" \
    "[FAIL] docs/guide.md:1: no frontmatter block (VitePress needs \`title:\` on line 2)
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T1 fails on a frontmatter without a title" {
  printf '%s\n' '---' 'quadrant: how-to' '---' '# guide' '## Steps' >"$DOCS/guide.md"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the page is the only finding" \
    "[FAIL] docs/guide.md:1: frontmatter has no title:
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T2 fails on a page with two H1 headings" {
  write_page guide '## Steps' '# Second'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "both lines are in the only finding" \
    "[FAIL] docs/guide.md: 2 H1 heading(s) (lines: 6, 8)
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T2 fails on a heading that skips a level" {
  write_page guide '## Steps' '#### Deep'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the heading is the only finding" \
    "[FAIL] docs/guide.md:8: H4 'Deep' follows H2 (skipped level)
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T3 fails on a link to a missing page" {
  write_page guide '## Steps' '[Gone](./gone.md)'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the link is the only finding" \
    "[FAIL] docs/guide.md:8: link target './gone.md' resolves to no page
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T3 fails on an anchor that its page does not have" {
  write_page guide '## Steps' '[Gone](./index.md#gone)'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the anchor is the only finding" \
    "[FAIL] docs/guide.md:8: anchor '#gone' not found in docs/index.md
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T3 does not check an https link" {
  write_page guide '## Steps' '[Site](https://example.invalid/gone.md#gone)'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the link of the page index is the only one T3 counts" \
    "[PASS] all 1 docs link(s) and their anchors resolve" "$(grep 'docs link(s)' <<<"$output")"
}

@test "T4 fails without a sidebar.ts" {
  rm "$DOCS/.vitepress/sidebar.ts"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the missing file is the only finding" \
    "[FAIL] docs/.vitepress/sidebar.ts not found
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T4 fails on a sidebar link to a missing page" {
  echo "{ text: 'Gone', link: '/gone' }," >>"$DOCS/.vitepress/sidebar.ts"
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the link is the only finding" \
    "[FAIL] docs/.vitepress/sidebar.ts:2: link '/gone' resolves to no page
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T5 fails on an orphan page, also when it links to itself" {
  write_page extra '[Top](#extra)'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the page is the only finding" \
    "[FAIL] docs/extra.md: orphan — not in the sidebar/nav and no page links to it
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

@test "T5 passes a page that only a link reaches" {
  write_page extra
  write_page guide '## Steps' '[Extra](./extra.md)'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "T5 passes and lists the page" \
    "[PASS] no orphan pages
[INFO] 1 page(s) reachable only through links, not the sidebar: docs/extra.md" \
    "$(grep -A 1 'no orphan pages' <<<"$output")"
}

@test "T6 fails on a placeholder outside code" {
  write_page guide '## Steps' 'Set <name> first.'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the placeholder is the only finding" \
    "[FAIL] docs/guide.md:8: '<name>' outside backticks is parsed as a Vue element — wrap it in \`code\`
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
}

# T6 drops what stands between two backticks of one paragraph. The empty
# lines in the fence keep its placeholder out of that, so the fence alone
# makes it pass.
@test "T6 passes a placeholder in backticks and one in a fence" {
  # shellcheck disable=SC2016 # the backticks are Markdown
  write_page guide '## Steps' 'Set `<name>` first.' '```text' '' '<name>' '' '```'
  run bash "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "T6 passes" "[PASS] no bare angle-bracket placeholder in prose" \
    "$(grep 'placeholder in prose' <<<"$output")"
}

@test "--full says how to install VitePress when node_modules lacks it" {
  mkdir "$TREE/node_modules"
  stub_on npm '*'
  run with_stubs bash "$TREE/$AUDIT" --full
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the missing package is all it says about the build" \
    "=== Authoritative gate — npm run docs:build ===
[INFO] node_modules/vitepress missing — run: npm ci" "$(grep 'npm' <<<"$output")"
  assert_eq "npm is not called" "" "$(stub_calls npm)"
}

@test "--full passes when the docs build exits 0" {
  mkdir -p "$TREE/node_modules/vitepress"
  stub_on npm '*'
  run with_stubs bash "$TREE/$AUDIT" --full
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "the build passes" "[PASS] npm run docs:build: clean" \
    "$(grep 'docs:build:' <<<"$output")"
  assert_eq "npm runs the build alone" "run --silent docs:build" "$(stub_calls npm)"
}

@test "--full fails when the docs build exits 1" {
  mkdir -p "$TREE/node_modules/vitepress"
  stub_on npm '*' --rc 1
  run with_stubs bash "$TREE/$AUDIT" --full
  assert_eq "the audit exits 1" 1 "$status"
  assert_eq "the build is the only finding" \
    "[FAIL] npm run docs:build failed — rerun it without --silent for the dead-link report
[FAIL] doc-structure findings above" "$(grep '^\[FAIL\]' <<<"$output")"
  assert_eq "npm runs the build alone" "run --silent docs:build" "$(stub_calls npm)"
}

@test "without python3 the audit skips its checks and exits 0" {
  local bin="$BATS_TEST_TMPDIR/bin"
  mkdir "$bin"
  ln -s "$(command -v dirname)" "$bin/dirname"
  run env PATH="$bin" "$BASH" "$TREE/$AUDIT"
  assert_eq "the audit exits 0" 0 "$status"
  assert_eq "it prints nothing but the reason" "[INFO] python3 not on PATH — T1–T6 skipped" "$output"
}
