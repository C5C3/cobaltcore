// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package dashboards_test validates the shipped Grafana dashboard JSON
// against the metrics contract exposed by the OVN operator.
package dashboards_test

import (
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/ovn/internal/metrics"
)

// TestDashboard checks that the shipped dashboard parses, carries the
// OVN panel set, and references only metrics the operator registers (see
// testutil.AssertOperatorDashboard).
func TestDashboard(t *testing.T) {
	testutil.AssertOperatorDashboard(t, testutil.OperatorDashboard{
		Path:         "ovn-operator.json",
		UID:          "ovn-operator",
		MetricPrefix: "ovn_operator",
		MinPanels:    6,
		RequiredPanels: []string{
			// The backup panel surfaces the per-CR ovn_operator_backup_*
			// collectors, the only view on the database backups the CronJob
			// writes.
			"backup duration p95 and failure rate",
		},
		RecordMetrics: func(g Gomega, probe string) {
			g.Expect(metrics.Register()).To(Succeed())
			metrics.RecordBackup(probe, probe, "succeeded", 0)
		},
		DeleteMetrics: func(probe string) { metrics.DeleteForOVNCentral(probe, probe) },
	})
}
