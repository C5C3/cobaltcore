// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the Keystone operator entrypoint wiring. They assert against the
// package-level scheme this binary hands to bootstrap.Run, without standing up
// a cluster or envtest.
package main

import (
	"testing"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/keystone/internal/controller"
)

// TestRemoteChildKindsAreRegisteredInTheScheme checks every remote child kind
// against the scheme main.go hands to bootstrap.Run. A kind it does not know
// fails SetupWithManager at startup and is caught nowhere else (see
// testutil.AssertRemoteChildKindsRegistered).
//
// This list is the longest of the converted operators and spans five schemes,
// which is what makes the guard worth its own test file here.
func TestRemoteChildKindsAreRegisteredInTheScheme(t *testing.T) {
	testutil.AssertRemoteChildKindsRegistered(t, scheme, controller.KeystoneRemoteChildKinds...)
}
