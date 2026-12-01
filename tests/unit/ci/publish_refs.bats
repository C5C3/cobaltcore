#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that the binary cache token reaches the protected refs only: every
# cachix-auth-token: line under .github/workflows/ passes CACHIX_AUTH_TOKEN
# on a push or dispatch run of main or a stable/ branch and the empty string
# everywhere else, and secrets.CACHIX_AUTH_TOKEN appears in no other form
# under .github/. A pull request, a fork's included, and every other ref read
# the cobaltcore cache without writing to it. The check fails on a directory
# without any cachix-auth-token: line, which would otherwise pass on nothing.
#
# docs/reference/ci-cd/ci-security.md describes the trust model.
#
# Usage: bin/bats tests/unit/ci/publish_refs.bats

load '../../lib/bats/common'

GITHUB_DIR="$PROJECT_ROOT/.github"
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
