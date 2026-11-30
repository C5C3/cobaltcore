#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify the style-budget count of the check-doc-expressions skill on
# fixtures: the default set of pages, the row of a page with its cells per
# device, the text that is not counted, the options --strict, --page and
# --top, the two errors for a missing path, and the run without python3.
#
# count-style-budget.sh takes the directory four levels above itself as the
# root of the pages, so setup copies it and count_style_budget.py into a
# temporary tree without pages, and each test writes its own.
#
# The count needs python3, and without it every test is skipped. The test of
# a run without python3 gives the script a PATH that holds dirname alone. The
# label budget, the advisory cells bold, bold-lead and one-list, and the
# words that only look like a device are left out.
#
# Usage: bin/bats tests/unit/ci/count_style_budget.bats

load '../../lib/bats/common'

SKILL_DIR=".claude/skills/check-doc-expressions/scripts"
COUNT="$SKILL_DIR/count-style-budget.sh"

# write_page <path> <line>...: a page of the tree.
write_page() {
  local page="$TREE/$1"
  shift
  mkdir -p "${page%/*}"
  printf '%s\n' "$@" >"$page"
}

# nonzero_row: the first row of the last run without its cells that are 0.
nonzero_row() {
  sed -E 's, [a-z-]+=0(\(0\.0/k\))?,,g' <<<"${lines[0]}"
}

setup() {
  require_tool python3
  TREE="$BATS_TEST_TMPDIR/tree"
  mkdir -p "$TREE/$SKILL_DIR"
  cp "$PROJECT_ROOT/$COUNT" "$PROJECT_ROOT/$SKILL_DIR/count_style_budget.py" "$TREE/$SKILL_DIR/"
}

@test "without a path it counts docs/**/*.md but .vitepress, and README.md" {
  write_page docs/index.md 'A page.'
  write_page docs/guides/deep/page.md 'A page.'
  write_page docs/.vitepress/page.md 'A page.'
  write_page README.md 'A page.'
  write_page CHANGES.md 'A page.'
  run bash "$TREE/$COUNT"
  assert_eq "it exits 0" 0 "$status"
  assert_eq "the three pages have a row each" \
    "[PASS] docs/guides/deep/page.md
[PASS] docs/index.md
[PASS] README.md" "$(sed -n 's/ words=2 .*//p' <<<"$output")"
  assert_eq "the total counts them" \
    "[INFO] 3 page(s), 0 over budget; '!' marks a budget overage; anti and aph are candidates, bold-lead and one-list are advisory" \
    "${lines[${#lines[@]} - 1]}"
}

@test "the row of a page over its budget is marked, and the count exits 0" {
  write_page docs/page.md 'It is precisely typed.'
  run bash "$TREE/$COUNT"
  assert_eq "it exits 0" 0 "$status"
  assert_eq "the row has [OVER], a ! at the device and the excess" \
    "[OVER] docs/page.md words=4 em=0(0.0/k) ital=0(0.0/k) anti=0 call=0 aph=0 filler=1! slang=0 label=0 bold=0 bold-lead=0 one-list=0 excess=1.0" \
    "${lines[0]}"
}

@test "--strict exits 1 with the number of pages over their budget" {
  write_page docs/over.md 'It is precisely typed.'
  write_page docs/within.md 'It is typed.'
  run bash "$TREE/$COUNT" --strict
  assert_eq "it exits 1" 1 "$status"
  assert_eq "the last line counts the one page" \
    "[FAIL] 1 page(s) over the STYLE_GUIDE.md budget" "${lines[${#lines[@]} - 1]}"
}

# check_device <device>: a page that uses the device twice, and no other one,
# has a 2 in the cell of that device and 0 in every other cell. The
# allowances make two em-dashes, italics or callouts no overage.
check_device() {
  local row
  case "$1" in
    em-dashes)
      write_page docs/page.md 'The first — and the second — part.'
      row="[PASS] docs/page.md words=6 em=2(333.3/k)"
      ;;
    italics)
      write_page docs/page.md 'The *first* and the _second_ part.'
      row="[PASS] docs/page.md words=6 ital=2(333.3/k)"
      ;;
    antithesis)
      write_page docs/page.md 'It reads the file rather than the cache, not the network.'
      row="[OVER] docs/page.md words=11 anti=2! excess=1.0"
      ;;
    callouts)
      write_page docs/page.md '::: tip' 'First.' ':::' '::: warning' 'Second.' ':::'
      row="[PASS] docs/page.md words=2 call=2"
      ;;
    aphorisms)
      write_page docs/page.md 'The operator reads the resource. Nothing else does.' '' \
        'The job copies the old volume. The data stays.'
      row="[OVER] docs/page.md words=17 aph=2! excess=1.0"
      ;;
    filler)
      write_page docs/page.md 'The first-class field is precisely typed.'
      row="[OVER] docs/page.md words=6 filler=2! excess=2.0"
      ;;
    slang)
      write_page docs/page.md 'Turn the knob and stamp the image.'
      row="[OVER] docs/page.md words=7 slang=2! excess=2.0"
      ;;
  esac
  run bash "$TREE/$COUNT"
  assert_eq "it exits 0" 0 "$status"
  assert_eq "the row counts $1 twice and nothing else" "$row" "$(nonzero_row)"
}

for device in em-dashes italics antithesis callouts aphorisms filler slang; do
  bats_test_function --description "the row of a page counts $device" -- check_device "$device"
done

# The counted text comes last, so a fence or a comment must also end.
@test "text in a fence, an HTML comment and inline code is not counted" {
  # shellcheck disable=SC2016 # the backticks are Markdown
  write_page docs/page.md '```text' 'precisely' '```' '<!--' 'precisely' '-->' \
    'It is precisely typed, as `precisely` says.'
  run bash "$TREE/$COUNT"
  assert_eq "it exits 0" 0 "$status"
  assert_eq "the plain one of the four is the only one in the row" \
    "[OVER] docs/page.md words=7 filler=1! excess=1.0" "$(nonzero_row)"
}

# The comment is stripped, but its lines count for the line numbers. The page
# is over its budget, which is no failure without --strict.
@test "--page lists each hit with its page, line, device and text" {
  write_page docs/page.md '<!--' 'A comment.' '-->' 'The *first* part.' '' \
    'The last part comes second — precisely.'
  run bash "$TREE/$COUNT" --page "$TREE/docs/page.md"
  assert_eq "it exits 0" 0 "$status"
  assert_eq "the hits follow the row of the page" \
    "[OVER] docs/page.md words=9 em=1(111.1/k) ital=1(111.1/k) filler=1! excess=1.0
  docs/page.md:4: ital: *first*
  docs/page.md:6: em: The last part comes second — precisely.
  docs/page.md:6: filler: part comes second — precisely." "$(nonzero_row)
$(sed 1d <<<"$output")"
}

@test "--top 1 lists the page with the highest excess alone" {
  write_page docs/first.md 'It is precisely typed.'
  write_page docs/second.md 'The first-class field is precisely typed.'
  run bash "$TREE/$COUNT" --top 1
  assert_eq "it exits 0" 0 "$status"
  assert_eq "one row ends the output" \
    "[INFO] top 1 by excess:
[INFO]     2.0  docs/second.md  (filler 2/0)" "$(sed -n '/by excess:/,$p' <<<"$output")"
}

@test "a path that does not exist exits 2" {
  run --separate-stderr bash "$TREE/$COUNT" "$TREE/docs/gone.md"
  assert_eq "it exits 2" 2 "$status"
  assert_eq "the error names the path" \
    "error: no such file or directory: $TREE/docs/gone.md" "$stderr"
}

@test "--page with a page that does not exist exits 2" {
  run --separate-stderr bash "$TREE/$COUNT" --page "$TREE/docs/gone.md"
  assert_eq "it exits 2" 2 "$status"
  assert_eq "the error names the page" "error: no such page: $TREE/docs/gone.md" "$stderr"
}

@test "without python3 the count is skipped and exits 0" {
  local bin="$BATS_TEST_TMPDIR/bin"
  mkdir "$bin"
  ln -s "$(command -v dirname)" "$bin/dirname"
  run env PATH="$bin" "$BASH" "$TREE/$COUNT"
  assert_eq "it exits 0" 0 "$status"
  assert_eq "it prints nothing but the reason" \
    "[INFO] python3 not on PATH — style-budget count skipped" "$output"
}
