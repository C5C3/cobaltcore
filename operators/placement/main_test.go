// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the Placement operator entrypoint wiring. They assert against the
// package-level scheme this binary hands to bootstrap.Run, without standing up
// a cluster or envtest.
package main

import (
	"testing"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/placement/internal/controller"
)

// TestRemoteChildKindsAreRegisteredInTheScheme checks every remote child kind
// against the scheme main.go hands to bootstrap.Run. A kind it does not know
// fails SetupWithManager at startup and is caught nowhere else (see
// testutil.AssertRemoteChildKindsRegistered).
func TestRemoteChildKindsAreRegisteredInTheScheme(t *testing.T) {
	testutil.AssertRemoteChildKindsRegistered(t, scheme, controller.PlacementRemoteChildKinds...)
}
