// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides Nova-specific test utilities for envtest integration tests.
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

// nova is the envtest layout of the Nova operator. The reconciler registers ESO
// (the credential gate and the store watches), Gateway API (HTTPRoute), MariaDB
// (database provisioning and the cluster watch) and the VerticalPodAutoscaler
// (the VPA step and its Owns leg).
var nova = commonenvtest.Operator{
	Name: "Nova",
	Dir:  commonenvtest.CallerModuleDir(),
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		esov1.AddToScheme,
		gatewayv1.Install,
		mariadbv1alpha1.AddToScheme,
		vpav1.AddToScheme,
	},
}

// SetupNovaEnvTest starts the Nova CRD and webhooks (see Operator.Setup). The
// installed webhook configurations carry the Nova entries, so registerWebhooks
// has to serve that handler.
var SetupNovaEnvTest = nova.Setup

// SetupNovaEnvTestNoWebhook starts only the Nova CRD (see
// Operator.SetupNoWebhook). Tests use it for the targetClusterRef transition
// rules, the two-schema rules on spec.apiDatabase and spec.database, and the
// console-proxy pairing rules, which the validating webhook also checks.
var SetupNovaEnvTestNoWebhook = nova.SetupNoWebhook

// SetupNovaEnvTestWithController starts the Nova CRD, the webhooks, the shared
// fake CRDs and the reconciler registerController wires (see
// Operator.SetupWithController).
var SetupNovaEnvTestWithController = nova.SetupWithController
