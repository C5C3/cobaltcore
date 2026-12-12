// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package dashboards_test validates the shipped Grafana dashboard JSON
// against the metrics contract exposed by the Nova operator.
package dashboards_test

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/nova/internal/metrics"
)

// TestDashboard checks that the shipped dashboard parses, carries the
// Nova panel set, and references only metrics the operator registers (see
// testutil.AssertOperatorDashboard).
func TestDashboard(t *testing.T) {
	testutil.AssertOperatorDashboard(t, testutil.OperatorDashboard{
		Path:         "nova-operator.json",
		UID:          "nova-operator",
		MetricPrefix: "nova_operator",
		MinPanels:    5,
		RequiredPanels: []string{
			// The db-sync panel surfaces the per-CR nova_operator_db_sync_*
			// collectors, which the sibling operators also expose.
			"db_sync duration p95 and failure rate",
			// The archive panel is the only view of a job that runs on a schedule
			// rather than on a reconcile, so an archival that silently stopped is
			// visible nowhere else.
			"db_archive runs per result",
		},
		RecordMetrics: func(g Gomega, probe string) {
			g.Expect(metrics.Register()).To(Succeed())
			metrics.RecordDBSync(probe, probe, "succeeded", 0)
			metrics.RecordDBArchive(probe, probe, "succeeded", 0)
		},
		DeleteMetrics: func(probe string) { metrics.DeleteForNova(probe, probe) },
	})
}
