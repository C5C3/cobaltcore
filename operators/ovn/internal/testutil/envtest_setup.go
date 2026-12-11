// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides OVN-specific test utilities for envtest integration tests.
package testutil

import (
	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"

	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
)

// SkipIfEnvTestUnavailable re-exports the common skip guard for envtest-based
// integration tests. Call as the first statement in each integration test function.
var SkipIfEnvTestUnavailable = commonenvtest.SkipIfEnvTestUnavailable

// ovn is the envtest layout of the OVN operator. The OVNCentral and OVNChassis
// reconcilers register cert-manager (the Certificates the TLS step applies and
// watches) and the VerticalPodAutoscaler (the VPA steps).
var ovn = commonenvtest.Operator{
	Name: "OVN",
	Dir:  commonenvtest.CallerModuleDir(),
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		certmanagerv1.AddToScheme,
		vpav1.AddToScheme,
	},
}

// SetupOVNEnvTest starts the OVNCentral and OVNChassis CRDs and webhooks (see
// Operator.Setup). The installed webhook configurations carry both kinds, so
// registerWebhooks has to serve both handlers.
var SetupOVNEnvTest = ovn.Setup

// SetupOVNEnvTestNoWebhook starts only the OVN CRDs (see
// Operator.SetupNoWebhook).
var SetupOVNEnvTestNoWebhook = ovn.SetupNoWebhook

// SetupOVNEnvTestWithController starts the OVN CRDs, the webhooks, the shared
// fake CRDs and the OVNCentral and OVNChassis reconcilers registerController
// wires (see Operator.SetupWithController).
var SetupOVNEnvTestWithController = ovn.SetupWithController
