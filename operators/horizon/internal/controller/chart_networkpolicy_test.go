// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/c5c3/cobaltcore/internal/common/naming"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

// TestChartNetworkPolicy_AdmitsAPIHealthCheck guards the egress rule the
// chart's opt-in NetworkPolicy hard-codes for the health check: it must admit
// the target port of the API Service on the pods labelled the way this operator
// labels its API pods, since an enforcing CNI judges the probe after the Service
// DNAT.
func TestChartNetworkPolicy_AdmitsAPIHealthCheck(t *testing.T) {
	horizon := &horizonv1alpha1.Horizon{ObjectMeta: metav1.ObjectMeta{Name: "horizon", Namespace: "openstack"}}
	apiPod := naming.ComponentLabels(horizonv1alpha1.AppName, horizon.Name, naming.ComponentAPI)
	svc := buildHorizonService(horizon, true)

	testutil.AssertChartAdmitsServiceTargetPort(t, filepath.Join("..", "..", "helm", "horizon-operator"), apiPod, svc)
}
