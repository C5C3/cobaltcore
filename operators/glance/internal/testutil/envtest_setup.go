// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides Glance-specific test utilities for envtest integration tests.
package testutil

import (
	"context"
	"testing"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
)

// SkipIfEnvTestUnavailable re-exports the common skip guard for envtest-based
// integration tests. Call as the first statement in each integration test function.
var SkipIfEnvTestUnavailable = commonenvtest.SkipIfEnvTestUnavailable

// glance is the envtest layout of the Glance operator. The GlanceReconciler and
// GlanceBackendReconciler register ESO (credential gates and store watches),
// Gateway API (HTTPRoute), MariaDB (database provisioning and the cluster watch)
// and the VerticalPodAutoscaler (the VPA step).
var glance = commonenvtest.Operator{
	Name: "Glance",
	Dir:  commonenvtest.CallerModuleDir(),
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		esov1.AddToScheme,
		gatewayv1.Install,
		mariadbv1alpha1.AddToScheme,
		vpav1.AddToScheme,
	},
}

// SetupGlanceEnvTest starts the Glance and GlanceBackend CRDs and webhooks (see
// Operator.Setup). The installed webhook configurations carry both kinds, so
// registerWebhooks has to serve both handlers.
var SetupGlanceEnvTest = glance.Setup

// SetupGlanceEnvTestNoWebhook starts only the Glance and GlanceBackend CRDs (see
// Operator.SetupNoWebhook).
var SetupGlanceEnvTestNoWebhook = glance.SetupNoWebhook

// SetupGlanceEnvTestWithController starts the Glance CRDs, the webhooks, the
// shared fake CRDs and the GlanceReconciler and GlanceBackendReconciler
// registerController wires (see Operator.SetupWithController). Unlike the other
// operators, it sets the manager-wide controller option SkipNameValidation to
// skipNameValidation, so the callback can register the production controllers
// unchanged.
func SetupGlanceEnvTestWithController(
	t testing.TB,
	skipNameValidation bool,
	addToScheme func(*k8sruntime.Scheme) error,
	registerWebhooks func(ctrl.Manager) error,
	registerController func(ctrl.Manager) error,
) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()

	cfg := glance.ControllerConfig(addToScheme, registerWebhooks, registerController)
	cfg.BuildManager = func(cfg *rest.Config, opts ctrl.Options) (ctrl.Manager, error) {
		opts.Controller.SkipNameValidation = &skipNameValidation
		return ctrl.NewManager(cfg, opts)
	}
	return commonenvtest.StartManagedEnvTest(t, cfg)
}
