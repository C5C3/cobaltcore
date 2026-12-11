// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the Neutron operator entrypoint wiring. They assert against the
// package-level scheme this binary hands to bootstrap.Run, without standing up
// a cluster or envtest.
package main

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/neutron/internal/controller"
)

// TestRemoteChildKindsAreRegisteredInTheScheme checks the remote child kinds
// against the scheme main.go hands to bootstrap.Run. A kind it does not know
// fails SetupWithManager at startup and is caught nowhere else (see
// testutil.AssertRemoteChildKindsRegistered). Both lists are checked because
// both controllers run in this binary and share its one scheme. The Neutron
// list is what pins mariadbv1alpha1.AddToScheme and gatewayv1.Install, because
// the three MariaDB kinds and HTTPRoute are the only entries outside client-go
// on either list.
func TestRemoteChildKindsAreRegisteredInTheScheme(t *testing.T) {
	for name, kinds := range map[string][]schema.GroupVersionKind{
		"Neutron":              controller.NeutronRemoteChildKinds,
		"NeutronMetadataAgent": controller.NeutronMetadataAgentRemoteChildKinds,
	} {
		t.Run(name, func(t *testing.T) {
			testutil.AssertRemoteChildKindsRegistered(t, scheme, kinds...)
		})
	}
}
