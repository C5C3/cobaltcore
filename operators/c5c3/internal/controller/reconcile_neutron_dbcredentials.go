// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// The Neutron DB-credential concern is the Keystone one in
// reconcile_dbcredentials.go, neutron-scoped and keystone-independent. Only its
// names, OpenBao role, and mode predicate live here; singleDBCredentialTarget
// derives the rest in the NEUTRON service namespace.

const (
	// neutronDBDynamicVaultRole is the OpenBao Kubernetes-auth role the Neutron
	// generator authenticates against; setup-auth.sh binds it to the
	// neutron-db-dynamic policy.
	neutronDBDynamicVaultRole = "neutron-db"
	// neutronDBCredentialServiceAccountName is the fixed ServiceAccount name the
	// neutron-db role binds (bound_service_account_names, setup-auth.sh), so the
	// two MUST STAY IN SYNC. dbCredentialServiceAccountName explains why a fixed
	// name is safe.
	neutronDBCredentialServiceAccountName = "neutron-db-creds" //nolint:gosec // G101 false positive: ServiceAccount name, not a credential.
)

// neutronDBCredentialSecretName is dbCredentialSecretName for the projected
// Neutron CR.
func neutronDBCredentialSecretName(cp *c5c3v1alpha1.ControlPlane) string {
	return neutronDBCredentialTarget(cp).secretName
}

// neutronDBCredentialClientCertName is dbCredentialClientCertName for the
// Neutron generator.
func neutronDBCredentialClientCertName(cp *c5c3v1alpha1.ControlPlane) string {
	return neutronDBCredentialTarget(cp).certName
}

// neutronDBCredentialTarget describes the Neutron DB-credential concern.
func neutronDBCredentialTarget(cp *c5c3v1alpha1.ControlPlane) dbCredentialTarget {
	return singleDBCredentialTarget(cp, "Neutron", "neutron", cp.NeutronNamespace(), neutronName(cp),
		neutronDBCredentialServiceAccountName, neutronDBDynamicVaultRole)
}

// neutronDBCredentialsDynamicEnabled is dbCredentialsDynamicEnabled for the
// database Neutron connects to, with services.neutron.databaseCredentialsMode as
// the per-service override. services.neutron is forbidden in External
// ControlPlanes, so the predicate needs no External short-circuit.
func neutronDBCredentialsDynamicEnabled(cp *c5c3v1alpha1.ControlPlane) bool {
	var override string
	if nn := cp.Spec.Services.Neutron; nn != nil {
		override = nn.DatabaseCredentialsMode
	}
	return dbCredentialModeIsDynamic(cp.DedicatedNeutronDatabase(), effectiveNeutronDatabase(cp), override)
}
