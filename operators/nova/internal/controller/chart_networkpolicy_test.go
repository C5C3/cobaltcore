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
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// TestChartNetworkPolicy_AdmitsAPIHealthCheck guards the egress rule the
// chart's opt-in NetworkPolicy hard-codes for the health check: it must admit
// the target port of the API Service on the pods labelled the way this operator
// labels its API pods. The e2e suite verifies the kindnet post-DNAT behavior.
// The keystone and placement operators check the chart's Keystone and Placement
// rules, since they own the ports and labels those rules admit.
func TestChartNetworkPolicy_AdmitsAPIHealthCheck(t *testing.T) {
	nova := &novav1alpha1.Nova{ObjectMeta: metav1.ObjectMeta{Name: "nova", Namespace: "openstack"}}
	apiPod := componentLabels(nova, naming.ComponentAPI)
	svc := buildAPIService(nova)

	testutil.AssertChartAdmitsServiceTargetPort(t, filepath.Join("..", "..", "helm", "nova-operator"), apiPod, svc)
}
