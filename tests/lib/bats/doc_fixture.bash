# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash

# The fixture helper of the tests that check a documentation figure or table
# against a copy of the files it describes, loaded after common.bash:
#
#   load '../../lib/bats/doc_fixture'
#
# Loaded under tests/unit/docs/ by chaos_suite_inventory,
# ci_image_publish_figure, ci_service_image_build_figure, ci_stage_overview,
# controlplane_call_order, controlplane_gate_graph, deploy_infra_step_list,
# deploy_overlay_table, diagrams_inventory, figure_constants,
# flux_dependency_table, novacompute_phase_figure, ovn_operator_lists,
# service_pipeline_steps and service_upgrade_phases_figure. Each of them
# builds its fixture with a build_fixture of its own and changes it with
# rewrite.
#
# Runs under Bash 3.2, like every native test file.

# rewrite <file> <sed-script>
# Applies the sed script to the file in place, with BSD and GNU sed alike.
# A failing script returns its status and leaves the file as it was.
rewrite() {
  sed "$2" "$1" >"$1.tmp" && mv "$1.tmp" "$1"
}
