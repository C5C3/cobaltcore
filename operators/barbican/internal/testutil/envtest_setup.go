// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides Barbican-specific test utilities for envtest integration tests.
package testutil

import (
	openbaov1alpha1 "github.com/dc-tec/openbao-operator/api/v1alpha1"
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

// barbican is the envtest layout of the Barbican operator. The
// BarbicanReconciler and BarbicanSecretStoreReconciler register ESO (credential
// gates and store watches), Gateway API (HTTPRoute), MariaDB (database
// provisioning and the cluster watch), openbao-operator (the OpenBaoCluster a
// managed store provisions against) and the VerticalPodAutoscaler (the VPA
// step).
var barbican = commonenvtest.Operator{
	Name: "Barbican",
	Dir:  commonenvtest.CallerModuleDir(),
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		esov1.AddToScheme,
		gatewayv1.Install,
		mariadbv1alpha1.AddToScheme,
		openbaov1alpha1.AddToScheme,
		vpav1.AddToScheme,
	},
}

// SetupBarbicanEnvTest starts the Barbican and BarbicanSecretStore CRDs and
// webhooks (see Operator.Setup). The installed webhook configurations carry
// both kinds, so registerWebhooks has to serve both handlers.
var SetupBarbicanEnvTest = barbican.Setup

// SetupBarbicanEnvTestNoWebhook starts only the Barbican and BarbicanSecretStore
// CRDs (see Operator.SetupNoWebhook).
var SetupBarbicanEnvTestNoWebhook = barbican.SetupNoWebhook

// SetupBarbicanEnvTestWithController starts the Barbican CRDs, the webhooks, the
// shared fake CRDs (openbao-operator among them) and the reconcilers
// registerController wires (see Operator.SetupWithController). The
// BarbicanReconciler and the BarbicanSecretStoreReconciler run in one manager.
// The callback builds the reconcilers, so a test that needs the store
// reconciler's OpenBao, token or clock seams injects them there.
var SetupBarbicanEnvTestWithController = barbican.SetupWithController
