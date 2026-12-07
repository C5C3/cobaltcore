// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The Cinder DB-credential concern is the Keystone one in
// reconcile_dbcredentials.go, cinder-scoped and keystone-independent. Only its
// names, OpenBao role, and mode predicate live here; singleDBCredentialTarget
// derives the rest in the CINDER service namespace.

const (
	// cinderDBDynamicVaultRole is the OpenBao Kubernetes-auth role the Cinder
	// generator authenticates against; setup-auth.sh binds it to the
	// cinder-db-dynamic policy.
	cinderDBDynamicVaultRole = "cinder-db"
	// cinderDBCredentialServiceAccountName is the fixed ServiceAccount name the
	// cinder-db role binds (bound_service_account_names, setup-auth.sh), so the
	// two MUST STAY IN SYNC. dbCredentialServiceAccountName explains why a fixed
	// name is safe.
	cinderDBCredentialServiceAccountName = "cinder-db-creds" //nolint:gosec // G101 false positive: ServiceAccount name, not a credential.
)

// cinderDBCredentialSecretName is dbCredentialSecretName for the projected
// Cinder CR.
func cinderDBCredentialSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return cinderDBCredentialTarget(cp).secretName
}

// cinderDBCredentialClientCertName is dbCredentialClientCertName for the
// Cinder generator.
func cinderDBCredentialClientCertName(cp *c5c3v1alpha1.ControlPlane) string {
	return cinderDBCredentialTarget(cp).certName
}

// cinderDBCredentialTarget describes the Cinder DB-credential concern.
func cinderDBCredentialTarget(cp *c5c3v1alpha1.ControlPlane) dbCredentialTarget {
	return singleDBCredentialTarget(cp, "Cinder", "cinder", cp.CinderNamespace(), cinderName(cp),
		cinderDBCredentialServiceAccountName, cinderDBDynamicVaultRole)
}

// cinderDBCredentialsDynamicEnabled is dbCredentialsDynamicEnabled for the
// database Cinder connects to, with services.cinder.databaseCredentialsMode as
// the per-service override. services.cinder is forbidden in External
// ControlPlanes, so the predicate needs no External short-circuit.
func cinderDBCredentialsDynamicEnabled(cp *c5c3v1alpha1.ControlPlane) bool {
	var override string
	if cd := cp.Spec.Services.Cinder; cd != nil {
		override = cd.DatabaseCredentialsMode
	}
	return dbCredentialModeIsDynamic(cp.DedicatedCinderDatabase(), effectiveCinderDatabase(cp), override)
}
