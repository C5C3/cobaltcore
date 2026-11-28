# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The helper of the native bats files that read the JSON a performance
# script writes, loaded after common.bash:
#
#   load '../../lib/bats/json'
#
# Loaded by perf_token_baseline, perf_baseline_py and
# perf_reconcile_benchmark_result_json under tests/unit/hack/. It reads no
# variable and needs python3, like the scripts these files test.
#
# Runs under Bash 3.2, like every native test file.

# json_field <file> <python expression over d>
# Prints the value of the expression as JSON, so null stays null and 0.01
# stays 0.01. A file that is missing or holds no JSON returns the status of
# python3, with its traceback on stderr.
json_field() {
  python3 -c 'import json, sys; d = json.load(open(sys.argv[1])); print(json.dumps(eval(sys.argv[2])))' "$1" "$2"
}
