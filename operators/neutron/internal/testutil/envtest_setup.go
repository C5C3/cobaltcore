// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides Neutron-specific test utilities for envtest integration tests.
package testutil

import (
	"context"
	"testing"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
	ovnv1alpha1 "github.com/c5c3/cobaltcore/operators/ovn/api/v1alpha1"
)

// SkipIfEnvTestUnavailable re-exports the common skip guard for envtest-based
// integration tests. Call as the first statement in each integration test function.
var SkipIfEnvTestUnavailable = commonenvtest.SkipIfEnvTestUnavailable

// neutron is the envtest layout of the Neutron operator. The Neutron and
// NeutronMetadataAgent reconcilers register ESO, Gateway API, MariaDB, the
// sibling OVN types their two refs resolve to, and the VerticalPodAutoscaler
// (the VPA step and its Owns leg). The OVN CRDs are installed next to the
// Neutron CRDs for the same refs.
var neutron = commonenvtest.Operator{
	Name:        "Neutron",
	Dir:         commonenvtest.CallerModuleDir(),
	SiblingCRDs: []string{"ovn"},
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		esov1.AddToScheme,
		gatewayv1.Install,
		mariadbv1alpha1.AddToScheme,
		ovnv1alpha1.AddToScheme,
		vpav1.AddToScheme,
	},
}

// SetupNeutronEnvTest starts the Neutron and NeutronMetadataAgent CRDs and
// webhooks (see Operator.Setup). The installed webhook configurations carry
// both kinds, so registerWebhooks has to serve both handlers.
var SetupNeutronEnvTest = neutron.Setup

// SetupNeutronEnvTestNoWebhook starts an envtest API server with the Neutron and
// NeutronMetadataAgent CRDs and the sibling OVN CRDs, and no webhooks (see
// Operator.SetupNoWebhook for when a test needs that).
//
// Both Neutron kinds reference the OVN kinds by name only, so the OVN CRD
// directory is not needed to admit them. It is installed anyway, with the
// controller scheme, so a controller test can create the OVNCentral or
// OVNChassis a reconciler resolves.
func SetupNeutronEnvTestNoWebhook(
	t testing.TB,
	addToScheme func(*k8sruntime.Scheme) error,
) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()
	return commonenvtest.SetupEnvTestWithCRDs(t, neutron.ControllerScheme(addToScheme), neutron.CRDDirs())
}

// SetupNeutronEnvTestWithController starts the Neutron and OVN CRDs, the
// webhooks, the shared fake CRDs and the Neutron and NeutronMetadataAgent
// reconcilers registerController wires (see Operator.SetupWithController).
var SetupNeutronEnvTestWithController = neutron.SetupWithController
