// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the Barbican DB-credentials concern
// (reconcile_barbican_dbcredentials.go): the per-service databaseCredentialsMode
// override plus the Static opt-out that decide the mode. TestSingleDBCredentialTargets
// pins the target. The predicate is pure data, so the fixture is a bare
// ControlPlane rather than a fake client.
package controller

import (
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// barbicanDBCredentialsControlPlane builds a ControlPlane on the managed SHARED
// database with a Barbican service block, the shape the Dynamic default applies
// to. The dedicated secret store is the cheapest of the two required
// spec.services.barbican.secretStore modes; the DB-credential concern reads
// neither.
func barbicanDBCredentialsControlPlane() *c5c3v1alpha1.ControlPlane {
	return &c5c3v1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "cp", Namespace: "default", Generation: 1},
		Spec: c5c3v1alpha1.ControlPlaneSpec{
			OpenStackRelease: "2026.1",
			Region:           "RegionOne",
			Infrastructure: &c5c3v1alpha1.InfrastructureSpec{
				Database: commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"},
					Database:   "keystone",
					SecretRef:  commonv1.SecretRefSpec{Name: "keystone-db"},
				},
			},
			Services: c5c3v1alpha1.ServicesSpec{
				Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
				Barbican: &c5c3v1alpha1.ServiceBarbicanSpec{
					SecretStore: c5c3v1alpha1.ServiceBarbicanSecretStoreSpec{
						Dedicated: &c5c3v1alpha1.BarbicanDedicatedSecretStoreSpec{},
					},
				},
			},
		},
	}
}

// TestBarbicanDBCredentialsDynamicEnabled covers the mode predicate on both
// values: the managed shared default is Dynamic, and each of the four routes onto
// the Static branch — the shared opt-out, the per-service override, a brownfield
// shared database, and a dedicated barbican database — falls closed.
func TestBarbicanDBCredentialsDynamicEnabled(t *testing.T) {
	for _, tt := range []struct {
		name    string
		apply   func(cp *c5c3v1alpha1.ControlPlane)
		dynamic bool
	}{
		{
			name:    "managed shared database defaults to Dynamic",
			apply:   func(*c5c3v1alpha1.ControlPlane) {},
			dynamic: true,
		},
		{
			name: "per-service Dynamic override wins over the shared Static mode",
			apply: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Infrastructure.Database.CredentialsMode = commonv1.CredentialsModeStatic
				cp.Spec.Services.Barbican.DatabaseCredentialsMode = commonv1.CredentialsModeDynamic
			},
			dynamic: true,
		},
		{
			name: "shared credentialsMode Static",
			apply: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Infrastructure.Database.CredentialsMode = commonv1.CredentialsModeStatic
			},
		},
		{
			name: "per-service databaseCredentialsMode Static",
			apply: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Barbican.DatabaseCredentialsMode = commonv1.CredentialsModeStatic
			},
		},
		{
			name: "brownfield shared database has no engine to issue from",
			apply: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Infrastructure.Database.ClusterRef = nil
			},
		},
		{
			// The validating webhook rejects a Dynamic mode on a dedicated barbican
			// database; a webhook-bypassed CR must still fall closed onto Static
			// rather than projecting a generator that could never sync (no engine
			// role exists for a dedicated instance).
			name: "dedicated barbican database, even with Dynamic written into the spec",
			apply: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Barbican.DedicatedBackingServices = &c5c3v1alpha1.BarbicanDedicatedBackingServicesSpec{
					Database: &commonv1.DatabaseSpec{
						ClusterRef:      &corev1.LocalObjectReference{Name: "cp-barbican-db"},
						CredentialsMode: commonv1.CredentialsModeDynamic,
						Database:        "barbican",
						SecretRef:       commonv1.SecretRefSpec{Name: "barbican-db"},
					},
				}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := barbicanDBCredentialsControlPlane()
			tt.apply(cp)
			g.Expect(barbicanDBCredentialsDynamicEnabled(cp)).To(Equal(tt.dynamic))
		})
	}
}
