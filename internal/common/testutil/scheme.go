// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"testing"

	"github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AssertRemoteChildKindsRegistered checks, in one subtest per kind named after
// it, that scheme creates every gvk and that the object carries metadata.
//
// An operator's remote child kinds drive two things at once: SetupWithManager
// builds a watch object per entry from the binary's scheme, and the teardown
// sweep lists through the same list. A kind the scheme does not know fails
// SetupWithManager, and the operator exits at startup. The controller package's
// own tests run against a scheme they build themselves, so only a check against
// the scheme main.go hands to bootstrap.Run catches a kind added to the list
// without its AddToScheme.
func AssertRemoteChildKindsRegistered(t *testing.T, scheme *runtime.Scheme, gvks ...schema.GroupVersionKind) {
	t.Helper()
	for _, gvk := range gvks {
		t.Run(gvk.String(), func(t *testing.T) {
			g := gomega.NewWithT(t)

			obj, err := scheme.New(gvk)

			g.Expect(err).NotTo(gomega.HaveOccurred(),
				"%s is swept and watched on target clusters, so this binary's scheme has to know it", gvk)

			_, isObject := obj.(client.Object)
			g.Expect(isObject).To(gomega.BeTrue(),
				"%s must carry object metadata for the watch leg and the ownership labels", gvk)
		})
	}
}

// AssertSchemeRecognizes checks that scheme recognises every gvk. A reconciler
// that creates, owns or watches a kind the scheme lacks crashes on its first
// reconcile with "no kind is registered for the type".
func AssertSchemeRecognizes(t testing.TB, scheme *runtime.Scheme, gvks ...schema.GroupVersionKind) {
	t.Helper()
	g := gomega.NewWithT(t)
	for _, gvk := range gvks {
		g.Expect(scheme.Recognizes(gvk)).To(gomega.BeTrue(),
			"scheme must recognise %s (a reconciler creates/owns/watches it)", gvk)
	}
}
