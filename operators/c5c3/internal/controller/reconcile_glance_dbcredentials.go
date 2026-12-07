// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The Glance DB-credential concern is the Keystone one in
// reconcile_dbcredentials.go, glance-scoped and keystone-independent. Only its
// names, OpenBao role, and mode predicate live here; singleDBCredentialTarget
// derives the rest in the GLANCE service namespace.

const (
	// glanceDBDynamicVaultRole is the OpenBao Kubernetes-auth role the Glance
	// generator authenticates against; setup-auth.sh binds it to the
	// glance-db-dynamic policy.
	glanceDBDynamicVaultRole = "glance-db"
	// glanceDBCredentialServiceAccountName is the fixed ServiceAccount name the
	// glance-db role binds (bound_service_account_names, setup-auth.sh), so the
	// two MUST STAY IN SYNC. dbCredentialServiceAccountName explains why a fixed
	// name is safe.
	glanceDBCredentialServiceAccountName = "glance-db-creds" //nolint:gosec // G101 false positive: ServiceAccount name, not a credential.
)

// glanceDBCredentialSecretName is dbCredentialSecretName for the projected
// Glance CR.
func glanceDBCredentialSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return glanceDBCredentialTarget(cp).secretName
}

// glanceDBCredentialClientCertName is dbCredentialClientCertName for the
// Glance generator.
func glanceDBCredentialClientCertName(cp *c5c3v1alpha1.ControlPlane) string {
	return glanceDBCredentialTarget(cp).certName
}

// glanceDBCredentialTarget describes the Glance DB-credential concern. The
// trailing space in its qualifier is kept on purpose (see prefix).
func glanceDBCredentialTarget(cp *c5c3v1alpha1.ControlPlane) dbCredentialTarget {
	return singleDBCredentialTarget(cp, "Glance ", "glance", cp.GlanceNamespace(), glanceName(cp),
		glanceDBCredentialServiceAccountName, glanceDBDynamicVaultRole)
}

// glanceDBCredentialsDynamicEnabled is dbCredentialsDynamicEnabled for the
// database Glance connects to, with services.glance.databaseCredentialsMode as
// the per-service override. services.glance is forbidden in External
// ControlPlanes, so the predicate needs no External short-circuit.
func glanceDBCredentialsDynamicEnabled(cp *c5c3v1alpha1.ControlPlane) bool {
	var override string
	if gl := cp.Spec.Services.Glance; gl != nil {
		override = gl.DatabaseCredentialsMode
	}
	return dbCredentialModeIsDynamic(cp.DedicatedGlanceDatabase(), effectiveGlanceDatabase(cp), override)
}
