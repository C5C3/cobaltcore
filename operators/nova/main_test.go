// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the Nova operator entrypoint wiring. They assert against the
// package-level scheme this binary hands to bootstrap.Run, without standing up a
// cluster or envtest.
package main

import (
	"slices"
	"testing"

	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/operators/nova/internal/controller"
)

// TestRemoteChildKindsAreRegisteredInTheScheme checks the remote child kinds
// of Nova and NovaCompute against the scheme main.go hands to bootstrap.Run. A
// kind it does not know fails SetupWithManager at startup and is caught nowhere
// else (see testutil.AssertRemoteChildKindsRegistered).
func TestRemoteChildKindsAreRegisteredInTheScheme(t *testing.T) {
	kinds := append(slices.Clone(controller.NovaRemoteChildKinds), controller.NovaComputeRemoteChildKinds...)
	testutil.AssertRemoteChildKindsRegistered(t, scheme, kinds...)
}
