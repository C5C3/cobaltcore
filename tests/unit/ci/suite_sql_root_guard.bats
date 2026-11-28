#!/usr/bin/env bats
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

# Verify that no e2e or lab suite logs in to MariaDB as a service's SQL user.
#
# Every service's SQL user carries a max_user_connections cap that the
# operator sizes for the service's own pods and Jobs. A suite that runs
# `mariadb -u<service-user>` spends a connection of that budget: the
# barbican upgrade suite failed with ERROR 1226 when its assert was the
# ninth connection on a cap of 8 held by a rolling fleet. A suite reads a
# service schema as root in the mariadb container instead:
#
#   sh -c 'MYSQL_PWD="$MARIADB_ROOT_PASSWORD" exec mariadb -uroot -N "$1" -e "$2"' _ <schema> "<statement>"
#
# The scan reads the tracked *.yaml and *.sh files under tests/e2e,
# tests/e2e-*, tests/lab and tests/lab-failover, drops comment lines, and
# reports path:line for every mariadb or mysql client invocation whose
# first -u argument is not root. Logins whose subject is the credential
# itself (pymysql connects in Jobs and test pods) do not go through the
# client and are not scanned.
#
# Usage: bin/bats tests/unit/ci/suite_sql_root_guard.bats

load '../../lib/bats/common'

# One shell word that is not a -u option and holds no |, ; or &.
WORD='([^-|;&[:space:]][^|;&[:space:]]*|-[^u|;&[:space:]][^|;&[:space:]]*|-)'

# A mariadb or mysql client word, the words that follow it in the same
# command, and its first -u option with the user it names.
CLIENT_USER="(^|[^[:alnum:]_.-])(mariadb|mysql)[[:space:]]+(${WORD}[[:space:]]+)*-u[[:space:]]*[\"']?[^[:space:]\"']+"

# A client invocation, as CLIENT_USER prints it, that names root.
ROOT_USER="-u[[:space:]]*[\"']?root\$"

# Print path:line:content for every non-comment line that holds a client
# invocation as another user than root. Reads the file list (NUL-separated)
# from stdin.
offending_lines() {
  local line invocations
  { xargs -0 grep -nHE -- "$CLIENT_USER" 2>/dev/null || true; } \
    | { grep -vE '^[^:]+:[0-9]+:[[:space:]]*#' || true; } \
    | while IFS= read -r line; do
      invocations="$(grep -oE -- "$CLIENT_USER" <<<"${line#*:*:}")"
      if grep -qvE -- "$ROOT_USER" <<<"$invocations"; then
        printf '%s\n' "$line"
      fi
    done
}

# Print the scanned files, NUL-separated. A pathspec `*` matches across `/`.
scanned_files() {
  (cd "$PROJECT_ROOT" \
    && git ls-files -z -- \
      'tests/e2e/*.yaml' 'tests/e2e/*.sh' \
      'tests/e2e-*/*.yaml' 'tests/e2e-*/*.sh' \
      'tests/lab/*.yaml' 'tests/lab/*.sh' \
      'tests/lab-failover/*.yaml' 'tests/lab-failover/*.sh')
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

# The detector has to catch a login as a service user in each spelling and
# let the root form, a comment and the container flag through, or the
# repo-wide scan below passes vacuously.
@test "the detector flags service-user logins and spares root" {
  local tmp
  tmp="$(mktemp "$BATS_TEST_TMPDIR/shapes.XXXXXX")"
  # shellcheck disable=SC1003,SC2016 # literal shell source, not expanded here
  printf '%s\n' \
    '  mariadb -ubarbican-basic -p"$PW" barbican_basic -N -e \' \
    '  sh -c '\''export MYSQL_PWD; MYSQL_PWD="$(cat)"; exec mariadb -unova-upgrade -N "$1" -e "SELECT 1"'\'' sh "$schema"' \
    '  mysql -u keystone -p"$PW" keystone -e "SELECT 1"' \
    '  mariadb -uroot -N -e "SELECT 1"; mariadb -ukeystone -N -e "SELECT 1"' \
    '  /usr/bin/mariadb -ukeystone -N -e "SELECT 1"' \
    '  '\''MYSQL_PWD="$MARIADB_ROOT_PASSWORD" exec mariadb -uroot -N "$1" -e "$2"'\'' _ barbican_basic \' \
    '  mariadb -u root -N -e "SELECT 1"' \
    '  # the old form ran mariadb -ubarbican-basic -p"$PW"' \
    '  OUT="$(kubectl exec -n "$NAMESPACE" openstack-db-0 -c mariadb -- sh -c \' \
    >"$tmp"

  local hits
  hits="$(printf '%s\0' "$tmp" | offending_lines | cut -d: -f2 | tr '\n' ' ')"
  rm -f "$tmp"

  assert_eq "flags exactly the five service-user lines" "1 2 3 4 5 " "$hits"
}

@test "no suite logs in to MariaDB as a service's SQL user" {
  if ! git -C "$PROJECT_ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    skip "not a git checkout (1 check skipped)"
  fi

  local files found
  files="$(scanned_files | tr '\0' '\n' | grep -c . || true)"
  assert_gte "the scan reads the suite files" "$files" 1

  found="$(scanned_files | (cd "$PROJECT_ROOT" && offending_lines))"
  if [[ -z "$found" ]]; then
    check_passed "no mariadb or mysql client logs in as another user than root"
  else
    while IFS= read -r line; do
      echo "    $line"
    done <<<"$found"
    # shellcheck disable=SC2016 # the hint quotes the root form literally
    fail 'client logins as a service user (read as root: sh -c '\''MYSQL_PWD="$MARIADB_ROOT_PASSWORD" exec mariadb -uroot -N "$1" -e "$2"'\'' _ <schema> "<statement>")'
  fi
}
