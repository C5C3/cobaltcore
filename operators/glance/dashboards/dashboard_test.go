// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package dashboards_test validates the shipped Grafana dashboard JSON
// against the metrics contract exposed by the Glance operator.
package dashboards_test

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/glance/internal/metrics"
)

// TestDashboard checks that the shipped dashboard parses, carries the
// Glance panel set, and references only metrics the operator registers (see
// testutil.AssertOperatorDashboard).
func TestDashboard(t *testing.T) {
	testutil.AssertOperatorDashboard(t, testutil.OperatorDashboard{
		Path:         "glance-operator.json",
		UID:          "glance-operator",
		MetricPrefix: "glance_operator",
		MinPanels:    4,
		RequiredPanels: []string{
			// The db-sync panel surfaces the per-CR glance_operator_db_sync_*
			// collectors, which the sibling operators also expose.
			"db_sync duration p95 and failure rate",
		},
		RecordMetrics: func(g Gomega, probe string) {
			g.Expect(metrics.Register()).To(Succeed())
			metrics.RecordDBSync(probe, probe, "succeeded", 0)
		},
		DeleteMetrics: func(probe string) { metrics.DeleteForGlance(probe, probe) },
	})
}
