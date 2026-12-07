// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The Barbican DB-credential concern is the Keystone one in
// reconcile_dbcredentials.go, barbican-scoped and keystone-independent. Only its
// names, OpenBao role, and mode predicate live here; singleDBCredentialTarget
// derives the rest in the BARBICAN service namespace.

const (
	// barbicanDBDynamicVaultRole is the OpenBao Kubernetes-auth role the Barbican
	// generator authenticates against; setup-auth.sh binds it to the
	// barbican-db-dynamic policy.
	barbicanDBDynamicVaultRole = "barbican-db"
	// barbicanDBCredentialServiceAccountName is the fixed ServiceAccount name the
	// barbican-db role binds (bound_service_account_names, setup-auth.sh), so the
	// two MUST STAY IN SYNC. dbCredentialServiceAccountName explains why a fixed
	// name is safe.
	barbicanDBCredentialServiceAccountName = "barbican-db-creds" //nolint:gosec // G101 false positive: ServiceAccount name, not a credential.
)

// barbicanDBCredentialSecretName is dbCredentialSecretName for the projected
// Barbican CR.
func barbicanDBCredentialSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return barbicanDBCredentialTarget(cp).secretName
}

// barbicanDBCredentialClientCertName is dbCredentialClientCertName for the
// Barbican generator.
func barbicanDBCredentialClientCertName(cp *c5c3v1alpha1.ControlPlane) string {
	return barbicanDBCredentialTarget(cp).certName
}

// barbicanDBCredentialTarget describes the Barbican DB-credential concern.
func barbicanDBCredentialTarget(cp *c5c3v1alpha1.ControlPlane) dbCredentialTarget {
	return singleDBCredentialTarget(cp, "Barbican", "barbican", cp.BarbicanNamespace(), barbicanName(cp),
		barbicanDBCredentialServiceAccountName, barbicanDBDynamicVaultRole)
}

// barbicanDBCredentialsDynamicEnabled is dbCredentialsDynamicEnabled for the
// database Barbican connects to, with
// services.barbican.databaseCredentialsMode as the per-service override.
// services.barbican is forbidden in External ControlPlanes, so the predicate
// needs no External short-circuit.
func barbicanDBCredentialsDynamicEnabled(cp *c5c3v1alpha1.ControlPlane) bool {
	var override string
	if bn := cp.Spec.Services.Barbican; bn != nil {
		override = bn.DatabaseCredentialsMode
	}
	return dbCredentialModeIsDynamic(cp.DedicatedBarbicanDatabase(), effectiveBarbicanDatabase(cp), override)
}
