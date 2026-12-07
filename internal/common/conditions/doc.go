// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package conditions provides helpers for managing metav1.Condition entries
// on Kubernetes resource status objects.
//
// IsReady and AllTrue read status only, for conditions whose writer never
// stamps observedGeneration. Observe, IsTrueAt and IsReadyAt also check the
// condition against the generation asked about, so a verdict reported for an
// earlier spec does not count for the current one.
package conditions
