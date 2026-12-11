// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package dashboards_test validates the shipped Grafana dashboard JSON
// against the metrics contract exposed by the Barbican operator.
package dashboards_test

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/barbican/internal/metrics"
)

// TestDashboard checks that the shipped dashboard parses, carries the
// Barbican panel set, and references only metrics the operator registers (see
// testutil.AssertOperatorDashboard).
func TestDashboard(t *testing.T) {
	testutil.AssertOperatorDashboard(t, testutil.OperatorDashboard{
		Path:         "barbican-operator.json",
		UID:          "barbican-operator",
		MetricPrefix: "barbican_operator",
		MinPanels:    6,
		RequiredPanels: []string{
			// The db-sync panel surfaces the per-CR barbican_operator_db_sync_*
			// collectors, which the sibling operators also expose.
			"db_sync duration p95 and failure rate",
			// The db-clean twin covers the recurring clean-up CronJob, which no
			// sibling operator runs.
			"db_clean duration p95 and failure rate",
			// The re-mint panel is the only view on AppRole credential rotation;
			// a reactive re-mint means the store was already serving a rejected
			// credential, so the panel must not silently disappear.
			"Secret-store AppRole re-mints per trigger",
		},
		RecordMetrics: func(g Gomega, probe string) {
			g.Expect(metrics.Register()).To(Succeed())
			metrics.RecordDBSync(probe, probe, "succeeded", 0)
			metrics.RecordDBClean(probe, probe, "succeeded", 0)
			metrics.RecordSecretStoreRemint(probe, probe, "proactive")
		},
		// The re-mint counter is keyed by the store CR, so it needs the second
		// helper.
		DeleteMetrics: func(probe string) {
			metrics.DeleteForBarbican(probe, probe)
			metrics.DeleteForBarbicanSecretStore(probe, probe)
		},
	})
}
