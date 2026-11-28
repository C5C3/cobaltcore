# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The helper of the native bats files that run hack/ci-dump-diagnostics.sh
# against fakes, loaded after common.bash and stubs.bash:
#
#   load '../../lib/bats/dump_diagnostics'
#
# Loaded by the six ci_dump_diagnostics_* files under tests/unit/hack/. It
# reads DUMP_SH, the path of the script, and STUB_DIR, which the first
# declared fake sets.
#
# Runs under Bash 3.2, like every native test file.

# run_dump [<VAR=value>...]
# Runs DUMP_SH with PATH limited to the fakes, /usr/bin and /bin, with
# OPERATOR empty and each given variable exported after it. Prints stdout
# and stderr together and returns the status of the script. Without a
# declared fake it fails, because the script would call the real kubectl.
run_dump() {
  if [ -z "${STUB_DIR:-}" ] || [ -z "$(ls -A "$STUB_DIR/bin" 2>/dev/null)" ]; then
    echo 'run_dump: declare the fakes first' >&2
    return 1
  fi
  (
    PATH="$STUB_DIR/bin:/usr/bin:/bin"
    export PATH
    env OPERATOR= "$@" bash "$DUMP_SH"
  ) 2>&1
}
