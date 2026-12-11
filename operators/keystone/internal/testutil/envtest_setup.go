// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides Keystone-specific test utilities for envtest integration tests.
package testutil

import (
	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
)

// SkipIfEnvTestUnavailable re-exports the common skip guard for envtest-based
// integration tests. Call as the first statement in each integration test function.
var SkipIfEnvTestUnavailable = commonenvtest.SkipIfEnvTestUnavailable

// keystone is the envtest layout of the Keystone operator. The reconciler
// registers every common external group: MariaDB, ESO, cert-manager, Gateway API
// and the VerticalPodAutoscaler.
var keystone = commonenvtest.Operator{
	Name:              "Keystone",
	Dir:               commonenvtest.CallerModuleDir(),
	ControllerSchemes: commonenvtest.CommonExternalSchemes(),
}

// SetupKeystoneEnvTest starts the Keystone CRDs and webhooks (see
// Operator.Setup).
var SetupKeystoneEnvTest = keystone.Setup

// SetupKeystoneEnvTestNoWebhook starts only the Keystone CRDs (see
// Operator.SetupNoWebhook). Tests use it for rules such as the CEL rule on
// spec.database that requires caBundleSecretRef.name and
// clientCertSecretRef.name when tls.enabled is true.
var SetupKeystoneEnvTestNoWebhook = keystone.SetupNoWebhook

// SetupMinimalEnvTest starts only the Keystone CRDs and returns an unstarted
// manager (see Operator.SetupMinimal), for tests that need a real FieldIndexer
// against a live API server without the full controller registration.
var SetupMinimalEnvTest = keystone.SetupMinimal

// SetupKeystoneEnvTestWithController starts the Keystone CRDs, the webhooks, the
// shared fake CRDs and the KeystoneReconciler registerController wires (see
// Operator.SetupWithController).
var SetupKeystoneEnvTestWithController = keystone.SetupWithController
