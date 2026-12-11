// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides Cinder-specific test utilities for envtest integration tests.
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

// cinder is the envtest layout of the Cinder operator. Its three reconcilers
// register ESO (the credential gate and the store watches), Gateway API
// (HTTPRoute), MariaDB (database provisioning and the cluster watch) and the
// VerticalPodAutoscaler (the VPA step).
var cinder = commonenvtest.Operator{
	Name: "Cinder",
	Dir:  commonenvtest.CallerModuleDir(),
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		esov1.AddToScheme,
		gatewayv1.Install,
		mariadbv1alpha1.AddToScheme,
		vpav1.AddToScheme,
	},
}

// SetupCinderEnvTest starts the Cinder, CinderBackend and CinderBackupBackend
// CRDs and webhooks (see Operator.Setup). The installed webhook configurations
// carry all three kinds, so registerWebhooks has to serve all three handlers.
var SetupCinderEnvTest = cinder.Setup

// SetupCinderEnvTestNoWebhook starts only the three Cinder CRDs (see
// Operator.SetupNoWebhook).
var SetupCinderEnvTestNoWebhook = cinder.SetupNoWebhook

// SetupCinderEnvTestWithController starts the three Cinder CRDs, the webhooks,
// the shared fake CRDs and the reconcilers registerController wires: the
// CinderReconciler, the CinderBackendReconciler and the
// CinderBackupBackendReconciler run in one manager (see
// Operator.SetupWithController).
var SetupCinderEnvTestWithController = cinder.SetupWithController
