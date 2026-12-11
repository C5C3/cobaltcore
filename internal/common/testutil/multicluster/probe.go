// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package multicluster

import (
	"errors"
	"testing"

	"github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
)

// AssertSetupFailsOnUnprobeableKinds runs setup once per probed kind, in a
// parallel subtest named after the kind, against an UnprobeableManager that
// answers every optional-kind probe but that one. setup has to return the
// probe's error: the operator must fail its start rather than run without the
// watch for a kind the cluster may serve. Every subtest builds its manager on
// scheme, which the managers only read. The subtests run in parallel, so setup
// builds a fresh reconciler on every call.
func AssertSetupFailsOnUnprobeableKinds(t *testing.T, scheme *runtime.Scheme, setup func(mcmanager.Manager) error, probed ...schema.GroupVersionKind) {
	t.Helper()
	for _, gvk := range probed {
		t.Run(gvk.Kind, func(t *testing.T) {
			t.Parallel()
			g := gomega.NewWithT(t)
			noAnswer := errors.New("connection refused")
			mgr := UnprobeableManager(t, scheme, gvk.GroupKind(), noAnswer)

			g.Expect(setup(mgr)).To(gomega.MatchError(noAnswer))
		})
	}
}
