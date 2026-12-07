// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The Placement DB-credential concern is the Keystone one in
// reconcile_dbcredentials.go, placement-scoped and keystone-independent. Only its
// names, OpenBao role, and mode predicate live here; singleDBCredentialTarget
// derives the rest in the PLACEMENT service namespace.

const (
	// placementDBDynamicVaultRole is the OpenBao Kubernetes-auth role the Placement
	// generator authenticates against; setup-auth.sh binds it to the
	// placement-db-dynamic policy.
	placementDBDynamicVaultRole = "placement-db"
	// placementDBCredentialServiceAccountName is the fixed ServiceAccount name the
	// placement-db role binds (bound_service_account_names, setup-auth.sh), so the
	// two MUST STAY IN SYNC. dbCredentialServiceAccountName explains why a fixed
	// name is safe.
	placementDBCredentialServiceAccountName = "placement-db-creds" //nolint:gosec // G101 false positive: ServiceAccount name, not a credential.
)

// placementDBCredentialSecretName is dbCredentialSecretName for the projected
// Placement CR.
func placementDBCredentialSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return placementDBCredentialTarget(cp).secretName
}

// placementDBCredentialClientCertName is dbCredentialClientCertName for the
// Placement generator.
func placementDBCredentialClientCertName(cp *c5c3v1alpha1.ControlPlane) string {
	return placementDBCredentialTarget(cp).certName
}

// placementDBCredentialTarget describes the Placement DB-credential concern.
// The trailing space in its qualifier is kept on purpose (see prefix).
func placementDBCredentialTarget(cp *c5c3v1alpha1.ControlPlane) dbCredentialTarget {
	return singleDBCredentialTarget(cp, "Placement ", "placement", cp.PlacementNamespace(), placementName(cp),
		placementDBCredentialServiceAccountName, placementDBDynamicVaultRole)
}

// placementDBCredentialsDynamicEnabled is dbCredentialsDynamicEnabled for the
// database Placement connects to, with
// services.placement.databaseCredentialsMode as the per-service override.
// services.placement is forbidden in External ControlPlanes, so the predicate
// needs no External short-circuit.
func placementDBCredentialsDynamicEnabled(cp *c5c3v1alpha1.ControlPlane) bool {
	var override string
	if pl := cp.Spec.Services.Placement; pl != nil {
		override = pl.DatabaseCredentialsMode
	}
	return dbCredentialModeIsDynamic(cp.DedicatedPlacementDatabase(), effectivePlacementDatabase(cp), override)
}
