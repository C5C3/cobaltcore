// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package dashboards_test validates the shipped Grafana dashboard JSON
// against the metrics contract exposed by the Cinder operator.
package dashboards_test

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/cinder/internal/metrics"
)

// TestDashboard checks that the shipped dashboard parses, carries the
// Cinder panel set, and references only metrics the operator registers (see
// testutil.AssertOperatorDashboard).
func TestDashboard(t *testing.T) {
	testutil.AssertOperatorDashboard(t, testutil.OperatorDashboard{
		Path:         "cinder-operator.json",
		UID:          "cinder-operator",
		MetricPrefix: "cinder_operator",
		MinPanels:    6,
		RequiredPanels: []string{
			// The db-sync panel surfaces the per-CR cinder_operator_db_sync_*
			// collectors, which the sibling operators also expose.
			"db_sync duration p95 and failure rate",
			// The purge panel is the only view of a job that runs on a schedule
			// rather than on a reconcile, so a purge that silently stopped is
			// visible nowhere else.
			"db_purge runs per result",
			// The service-remove panel covers the detach path: a failing run is
			// what holds a CinderBackend's finalizer.
			"service_remove duration p95 and failure rate",
		},
		RecordMetrics: func(g Gomega, probe string) {
			g.Expect(metrics.Register()).To(Succeed())
			metrics.RecordDBSync(probe, probe, "succeeded", 0)
			metrics.RecordDBPurge(probe, probe, "succeeded", 0)
			metrics.RecordServiceRemove(probe, probe, "succeeded", 0)
		},
		DeleteMetrics: func(probe string) { metrics.DeleteForCinder(probe, probe) },
	})
}
