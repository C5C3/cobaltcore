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
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// TestChartNetworkPolicy_AdmitsAPIHealthCheck guards the egress rule the
// chart's opt-in NetworkPolicy hard-codes for the health check: it must admit
// the target port of the API Service on the pods labelled the way this operator
// labels its API pods, since an enforcing CNI judges the probe after the Service
// DNAT.
func TestChartNetworkPolicy_AdmitsAPIHealthCheck(t *testing.T) {
	neutron := &neutronv1alpha1.Neutron{ObjectMeta: metav1.ObjectMeta{Name: "neutron", Namespace: "openstack"}}
	apiPod := componentLabels(neutron, naming.ComponentAPI)
	svc := buildNeutronService(neutron)

	testutil.AssertChartAdmitsServiceTargetPort(t, filepath.Join("..", "..", "helm", "neutron-operator"), apiPod, svc)
}
