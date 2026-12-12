// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/c5c3/cobaltcore/internal/common/naming"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// TestChartNetworkPolicy_AdmitsAPIHealthCheck guards the egress rule the
// chart's opt-in NetworkPolicy hard-codes for the health check: it must admit
// the target port of the API Service, with federation off and on, on the pods
// labelled the way this operator labels its API pods, since an enforcing CNI
// judges the probe after the Service DNAT.
func TestChartNetworkPolicy_AdmitsAPIHealthCheck(t *testing.T) {
	keystone := &keystonev1alpha1.Keystone{ObjectMeta: metav1.ObjectMeta{Name: "keystone", Namespace: "openstack"}}
	apiPod := componentLabels(keystone, naming.ComponentAPI)
	for _, federationActive := range []bool{false, true} {
		t.Run(fmt.Sprintf("federationActive=%t", federationActive), func(t *testing.T) {
			svc := buildKeystoneService(keystone, federationActive, true)

			testutil.AssertChartAdmitsServiceTargetPort(t, filepath.Join("..", "..", "helm", "keystone-operator"), apiPod, svc)
		})
	}
}

// TestNovaChartNetworkPolicy_AdmitsKeystoneAPI guards the egress rule the nova
// chart's opt-in NetworkPolicy hard-codes for the Keystone calls of the
// NovaCompute controller: it must admit the target port of the API Service,
// with federation off and on, on the pods labelled the way this operator labels
// its API pods, since an enforcing CNI judges the call after the Service DNAT.
func TestNovaChartNetworkPolicy_AdmitsKeystoneAPI(t *testing.T) {
	keystone := &keystonev1alpha1.Keystone{ObjectMeta: metav1.ObjectMeta{Name: "keystone", Namespace: "openstack"}}
	apiPod := componentLabels(keystone, naming.ComponentAPI)
	for _, federationActive := range []bool{false, true} {
		t.Run(fmt.Sprintf("federationActive=%t", federationActive), func(t *testing.T) {
			svc := buildKeystoneService(keystone, federationActive, true)

			testutil.AssertChartAdmitsServiceTargetPort(t, filepath.Join("..", "..", "..", "nova", "helm", "nova-operator"), apiPod, svc)
		})
	}
}
