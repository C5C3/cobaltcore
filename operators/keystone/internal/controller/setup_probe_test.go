// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	"github.com/c5c3/cobaltcore/internal/common/deployment"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
)

// TestSetupWithManager_FailsWhenAProbeGetsNoAnswer runs the setup against an
// API server that answers every optional-kind probe but one. The operator has
// to fail its start on that probe's error instead of running without the watch
// for a kind the cluster may serve.
func TestSetupWithManager_FailsWhenAProbeGetsNoAnswer(t *testing.T) {
	mctestutil.AssertSetupFailsOnUnprobeableKinds(t, testScheme(), func(mgr mcmanager.Manager) error {
		return (&KeystoneReconciler{}).SetupWithManager(mgr)
	}, httpRouteGVK, deployment.VPAGVK, certificateGVK)
}
