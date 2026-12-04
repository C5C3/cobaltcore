# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# Readers of a Markdown page for the tests that check a documentation page,
# loaded after common.bash:
#
#   load '../../lib/bats/markdown'
#
# headings, subsection, section and section_body take the page as their first
# argument and read nothing else; count_lines takes the text itself.
# Loaded under tests/unit/docs/ by:
#   - headings: dizzy_soak_docs, quick_start_metal_stack, quick_start_orders,
#     sizing_calibration_lab_measurement and the six
#     infrastructure_manifests_lab_* files;
#   - subsection: the six infrastructure_manifests_lab_* files;
#   - section: bgp_node_substrate, ovn_dynamic_routing and the
#     keystoneapplicationcredential, keystonecatalogentry, keystoneproject,
#     keystoneroleassignment, keystoneuser, mariadbdatabase and rabbitmqvhost
#     naming-convention files;
#   - section_body: guide_devstack_and_tested_by and the barbican,
#     barbican_secret_store, cinder, neutron, neutron_metadata_agent, nova,
#     ovn_central, ovn_chassis and placement naming-convention files;
#   - count_lines: infrastructure_manifests_lab_ceph,
#     infrastructure_manifests_lab_dizzy and
#     infrastructure_manifests_lab_prometheus.
#
# A fenced code block starts and ends at a line whose first non-blank
# characters are ``` or ~~~.
#
# Runs under Bash 3.2, like every native test file.

# headings <file> [<level>]
# Prints "<line>:<text>" for each heading outside fenced code. With a level
# such as "##", only the headings of that level.
headings() {
  awk -v level="${2-}" '
    /^[[:space:]]*(```|~~~)/ { fenced = !fenced; next }
    fenced { next }
    level == "" && /^#+ / { print NR ":" $0; next }
    level != "" && index($0, level " ") == 1 { print NR ":" $0 }
  ' "$1"
}

# subsection <file> <heading>
# Prints the lines below the heading line, fenced code included, up to the
# next heading of any level outside fenced code.
subsection() {
  awk -v heading="$2" '
    /^[[:space:]]*(```|~~~)/ { fenced = !fenced }
    !fenced && /^#+ / { if (inside) exit; if ($0 == heading) { inside = 1; next } }
    inside { print }
  ' "$1"
}

# section <file> <heading>
# Prints the lines after the heading line up to the next heading of the same
# or a higher level. Fenced code is not recognized.
section() {
  awk -v heading="$2" '
    BEGIN { level = index(heading, " ") - 1 }
    $0 == heading { in_section = 1; next }
    in_section && /^#+ / { n = index($0, " ") - 1; if (n <= level) exit }
    in_section { print }
  ' "$1"
}

# section_body <file> <heading>
# Prints the lines between "## <heading>" and the next "## " line. The
# heading is an extended regular expression, and blanks may follow it. A file
# that does not exist prints nothing with status 0: the test that reads the
# section reports the missing file itself.
section_body() {
  [[ -f "$1" ]] || return 0

  awk -v h="^## ${2}[[:space:]]*\$" '
    $0 ~ h { f = 1; next }
    f && /^## / { exit }
    f { print }
  ' "$1"
}

# count_lines <text> <line>
# Prints how many lines of the text equal the line once their leading blanks
# are cut. The line reaches awk through the environment, so a backslash in it
# stays one.
count_lines() {
  want="$2" awk '{ sub(/^[[:space:]]+/, "") } $0 == ENVIRON["want"] { n++ } END { print n + 0 }' <<<"$1"
}
