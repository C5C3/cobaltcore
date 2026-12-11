// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides Horizon-specific test utilities for envtest integration tests.
package testutil

import (
	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
)

// SkipIfEnvTestUnavailable re-exports the common skip guard for envtest-based
// integration tests. Call as the first statement in each integration test function.
var SkipIfEnvTestUnavailable = commonenvtest.SkipIfEnvTestUnavailable

// horizon is the envtest layout of the Horizon operator. The reconciler
// registers ESO, Gateway API and the VerticalPodAutoscaler.
var horizon = commonenvtest.Operator{
	Name: "Horizon",
	Dir:  commonenvtest.CallerModuleDir(),
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		esov1.AddToScheme,
		gatewayv1.Install,
		vpav1.AddToScheme,
	},
}

// SetupHorizonEnvTestNoWebhook starts only the Horizon CRD (see
// Operator.SetupNoWebhook). Tests use it for the spec.targetClusterRef
// transition rules, which the validating webhook also checks.
var SetupHorizonEnvTestNoWebhook = horizon.SetupNoWebhook

// SetupHorizonEnvTestWithController starts the Horizon CRD, the webhooks, the
// shared fake CRDs and the HorizonReconciler registerController wires (see
// Operator.SetupWithController).
var SetupHorizonEnvTestWithController = horizon.SetupWithController
