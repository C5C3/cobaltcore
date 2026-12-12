// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package dashboards_test validates the shipped Grafana dashboard JSON
// against the metrics contract exposed by the Neutron operator.
package dashboards_test

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/neutron/internal/metrics"
)

// TestDashboard checks that the shipped dashboard parses, carries the
// Neutron panel set, and references only metrics the operator registers (see
// testutil.AssertOperatorDashboard).
func TestDashboard(t *testing.T) {
	testutil.AssertOperatorDashboard(t, testutil.OperatorDashboard{
		Path:         "neutron-operator.json",
		UID:          "neutron-operator",
		MetricPrefix: "neutron_operator",
		MinPanels:    6,
		RequiredPanels: []string{
			// The db-sync panel surfaces the per-CR neutron_operator_db_sync_*
			// collectors, which the sibling operators also expose.
			"db_sync duration p95 and failure rate",
			// The ovn-db-sync twin covers the recurring neutron-ovn-db-sync-util
			// CronJob, which no sibling operator runs.
			"ovn_db_sync duration p95 and failure rate",
			// The runs-per-result panel is the only view that puts the two job
			// families side by side, so a schema migration that succeeds while
			// the OVN synchronisation fails is visible in one place.
			"db_sync and ovn_db_sync runs per result",
		},
		RecordMetrics: func(g Gomega, probe string) {
			g.Expect(metrics.Register()).To(Succeed())
			metrics.RecordDBSync(probe, probe, "succeeded", 0)
			metrics.RecordOVNDBSync(probe, probe, "succeeded", 0)
		},
		DeleteMetrics: func(probe string) { metrics.DeleteForNeutron(probe, probe) },
	})
}
