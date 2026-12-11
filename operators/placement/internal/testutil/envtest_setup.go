// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides Placement-specific test utilities for envtest integration tests.
package testutil

import (
	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
)

// SkipIfEnvTestUnavailable re-exports the common skip guard for envtest-based
// integration tests. Call as the first statement in each integration test function.
var SkipIfEnvTestUnavailable = commonenvtest.SkipIfEnvTestUnavailable

// placement is the envtest layout of the Placement operator. The reconciler
// registers ESO (credential gates and store watches), Gateway API (HTTPRoute),
// MariaDB (database provisioning and the cluster watch) and the
// VerticalPodAutoscaler (the VPA step).
var placement = commonenvtest.Operator{
	Name: "Placement",
	Dir:  commonenvtest.CallerModuleDir(),
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		esov1.AddToScheme,
		gatewayv1.Install,
		mariadbv1alpha1.AddToScheme,
		vpav1.AddToScheme,
	},
}

// SetupPlacementEnvTest starts the Placement CRD and webhooks (see
// Operator.Setup). The installed webhook configurations carry the Placement
// entries, so registerWebhooks has to serve that handler.
var SetupPlacementEnvTest = placement.Setup

// SetupPlacementEnvTestNoWebhook starts only the Placement CRD (see
// Operator.SetupNoWebhook).
var SetupPlacementEnvTestNoWebhook = placement.SetupNoWebhook

// SetupPlacementEnvTestWithController starts the Placement CRD, the webhooks,
// the shared fake CRDs and the PlacementReconciler registerController wires
// (see Operator.SetupWithController).
var SetupPlacementEnvTestWithController = placement.SetupWithController
