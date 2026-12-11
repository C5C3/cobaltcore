// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package dashboards_test validates the shipped Grafana dashboard JSON
// against the metrics contract exposed by the Horizon operator.
package dashboards_test

import (
	"testing"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
)

// TestDashboard checks that the shipped dashboard parses, carries the
// Horizon panel set, and references only metrics the operator registers (see
// testutil.AssertOperatorDashboard).
func TestDashboard(t *testing.T) {
	testutil.AssertOperatorDashboard(t, testutil.OperatorDashboard{
		Path:         "horizon-operator.json",
		UID:          "horizon-operator",
		MetricPrefix: "horizon_operator",
		MinPanels:    3,
	})
}
