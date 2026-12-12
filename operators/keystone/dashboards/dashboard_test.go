// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package dashboards_test validates the shipped Grafana dashboard JSON
// against the metrics contract exposed by the Keystone operator.
package dashboards_test

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/keystone/internal/metrics"
)

// TestDashboard checks that the shipped dashboard parses, carries the
// Keystone panel set, and references only metrics the operator registers (see
// testutil.AssertOperatorDashboard).
func TestDashboard(t *testing.T) {
	testutil.AssertOperatorDashboard(t, testutil.OperatorDashboard{
		Path:         "keystone-operator.json",
		UID:          "keystone-operator",
		MetricPrefix: "keystone_operator",
		MinPanels:    4,
		RecordMetrics: func(g Gomega, probe string) {
			g.Expect(metrics.Register()).To(Succeed())
			g.Expect(metrics.SetKeyRotationAge(probe, probe, probe, time.Now())).To(Succeed())
			metrics.RecordDBSync(probe, probe, "succeeded", 0)
		},
		DeleteMetrics: func(probe string) { metrics.DeleteForKeystone(probe, probe) },
	})
}
