// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the OVN operator entrypoint wiring. They assert against the
// package-level scheme this binary hands to bootstrap.Run, without standing up
// a cluster or envtest.
package main

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/ovn/internal/controller"
)

// TestRemoteChildKindsAreRegisteredInTheScheme checks the remote child kinds
// against the scheme main.go hands to bootstrap.Run. A kind it does not know
// fails SetupWithManager at startup and is caught nowhere else (see
// testutil.AssertRemoteChildKindsRegistered). Both lists are checked because
// both controllers run in this binary and share its one scheme. The OVNCentral
// list is what pins certmanagerv1.AddToScheme, because Certificate is the only
// kind outside client-go on either list.
func TestRemoteChildKindsAreRegisteredInTheScheme(t *testing.T) {
	for name, kinds := range map[string][]schema.GroupVersionKind{
		"OVNCentral": controller.OVNCentralRemoteChildKinds,
		"OVNChassis": controller.OVNChassisRemoteChildKinds,
	} {
		t.Run(name, func(t *testing.T) {
			testutil.AssertRemoteChildKindsRegistered(t, scheme, kinds...)
		})
	}
}
