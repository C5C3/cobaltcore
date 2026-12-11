// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package testutil provides c5c3-specific test utilities for envtest integration
// tests of the ControlPlane reconciler.
package testutil

import (
	"context"
	"testing"

	openbaov1alpha1 "github.com/dc-tec/openbao-operator/api/v1alpha1"
	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	esgenv1alpha1 "github.com/external-secrets/external-secrets/apis/generators/v1alpha1"
	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	ovnv1alpha1 "github.com/c5c3/cobaltcore/operators/ovn/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// SkipIfEnvTestUnavailable re-exports the common skip guard for envtest-based
// integration tests. Call as the first statement in each integration test
// function.
var SkipIfEnvTestUnavailable = commonenvtest.SkipIfEnvTestUnavailable

// c5c3 is the envtest layout of the c5c3 operator.
//
// SiblingCRDs lists the service operators whose CRDs a ControlPlane test
// installs:
//   - Keystone, Horizon, Glance, Placement, Barbican and Neutron, and with them
//     GlanceBackend, KeystoneIdentityBackend and BarbicanSecretStore, which the
//     reconciler Owns as children.
//   - Cinder (Cinder, CinderBackend, CinderBackupBackend): the child and the two
//     satellite kinds the reconciler projects and Owns for the block-storage
//     service.
//   - Nova, the child the reconciler projects and Owns for the compute service.
//   - OVN, for the OVNCentral the reconciler only reads and watches: it mirrors
//     the referenced central's readiness into OVNReady.
//
// ControllerSchemes are the external groups the ControlPlaneReconciler uses as
// typed client objects: MariaDB, the service operators, openbao-operator,
// external-secrets (v1, v1alpha1 and the generators) and K-ORC.
//
// DECISION Memcached (memcached.c5c3.io) is deliberately NOT registered. It
// ships no Go module, so the reconciler handles it as an
// *unstructured.Unstructured carrying cache.MemcachedGVK (see
// internal/common/cache). Its CRD is still loaded into envtest via the
// memcached-operator fake CRD dir so the apiserver can serve the unstructured
// object, but no scheme registration is required.
//
// DECISION cert-manager is NOT registered either. The ControlPlane reconciler
// references no cert-manager types (unlike the keystone reconciler), so adding
// certmanagerv1 to the scheme would promote an otherwise indirect dependency for
// no benefit. Its fake CRD remains loaded for parity with the shared fake_crds
// tree but needs no scheme entry.
var c5c3 = commonenvtest.Operator{
	Name: "c5c3",
	Dir:  commonenvtest.CallerModuleDir(),
	SiblingCRDs: []string{
		"keystone", "horizon", "glance", "placement", "barbican",
		"neutron", "cinder", "nova", "ovn",
	},
	ControllerSchemes: []func(*k8sruntime.Scheme) error{
		mariadbv1alpha1.AddToScheme,
		keystonev1alpha1.AddToScheme,
		horizonv1alpha1.AddToScheme,
		glancev1alpha1.AddToScheme,
		placementv1alpha1.AddToScheme,
		barbicanv1alpha1.AddToScheme,
		neutronv1alpha1.AddToScheme,
		cinderv1alpha1.AddToScheme,
		novav1alpha1.AddToScheme,
		ovnv1alpha1.AddToScheme,
		openbaov1alpha1.AddToScheme,
		esov1.AddToScheme,
		esov1alpha1.AddToScheme,
		esgenv1alpha1.AddToScheme,
		orcv1alpha1.AddToScheme,
	},
}

// SetupC5c3EnvTestWithController starts CRDDirectoryPaths, the ControlPlane
// webhook configurations, and a manager hosting the webhooks registerWebhooks
// sets up and the ControlPlaneReconciler registerController wires (see
// Operator.SetupWithController).
var SetupC5c3EnvTestWithController = c5c3.SetupWithController

// SetupC5c3EnvTestWithControllerAndCRDs is SetupC5c3EnvTestWithController with
// the CRD directories envtest loads taken from crdDirs. Integration tests pass
// BaselineCRDDirectoryPaths() to model a cluster missing the sibling
// service-operator CRDs, proving the ControlPlane controller starts when those
// kinds are unserved.
func SetupC5c3EnvTestWithControllerAndCRDs(
	t testing.TB,
	crdDirs []string,
	addToScheme func(*k8sruntime.Scheme) error,
	registerWebhooks func(ctrl.Manager) error,
	registerController func(ctrl.Manager) error,
) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()

	cfg := c5c3.ControllerConfig(addToScheme, registerWebhooks, registerController)
	cfg.CRDDirectoryPaths = crdDirs
	return commonenvtest.StartManagedEnvTest(t, cfg)
}

// CRDDirectoryPaths returns the absolute CRD directories envtest loads for a
// ControlPlane integration test: the c5c3 CRDs, the CRDs of every sibling
// service operator the reconciler projects, owns or watches, and every shared
// fake CRD dir (mariadb-operator, memcached-operator, external-secrets,
// cert-manager, k-orc, openbao-operator, ...), so the external operator kinds
// the reconciler create-or-updates resolve in the apiserver RESTMapper.
func CRDDirectoryPaths() []string {
	return c5c3.ControllerCRDDirs()
}

// BaselineCRDDirectoryPaths returns the absolute CRD directories for an envtest
// environment carrying only the c5c3 CRDs (controlplanes, credentialrotations,
// secretaggregates, ...) and every shared fake CRD dir under
// internal/common/testutil/fake_crds/*, the hard infrastructure baseline.
//
// The sibling service-operator CRDs (Keystone, Horizon, Glance, Placement, Barbican,
// Neutron — and with them GlanceBackend, KeystoneIdentityBackend and
// BarbicanSecretStore) plus the OVNCentral CRD are DELIBERATELY absent, so tests can
// prove the ControlPlane controller starts when those kinds are unserved. K-ORC IS
// served — its fake CRDs are part of the common fake dirs — because the K-ORC kinds
// are Owned unconditionally as hard dependencies (see optionalWatchObjects in
// crd_presence.go): the manager would fail to start without them. The two openbao.org kinds ARE served too, since their fake
// CRDs ship in those same common dirs, so the baseline also covers the mixed case a
// guarded leg has to survive: some optional CRDs installed, others not. Tests
// therefore exercise the intended partial state — the guarded service-operator legs
// are skipped while every unconditional infrastructure leg, K-ORC included, stays
// wired.
func BaselineCRDDirectoryPaths() []string {
	return append([]string{c5c3.CRDDir()}, commonenvtest.CommonFakeCRDDirs()...)
}

// SetupC5c3EnvTestNoWebhook starts only the c5c3 CRDs of config/crd/bases (see
// Operator.SetupNoWebhook). The sibling service-operator CRDs and the shared
// fake CRD directories are deliberately absent: the c5c3 CRDs admit objects
// without them, and the API package's CRD-only tests need nothing else in the
// API server.
var SetupC5c3EnvTestNoWebhook = c5c3.SetupNoWebhook

// C5c3WebhookDir returns the absolute path to the c5c3 webhook configuration
// directory.
func C5c3WebhookDir() string {
	return c5c3.WebhookDir()
}

// BuildControllerScheme creates a runtime.Scheme with every type the
// ControlPlaneReconciler needs: the c5c3 API types, core K8s types,
// apiextensions, and the external groups listed on c5c3. It is built fresh per
// call.
//
// It is exported for the dual-envtest multicluster test, which needs the scheme
// before StartManagedEnvTest runs: the manager, the target cluster's own client,
// and the kubeconfig provider's per-cluster clients all have to agree on it, and
// a client built on a scheme that does not know a CRD kind fails its first write
// with "no kind is registered".
func BuildControllerScheme(addToScheme func(*k8sruntime.Scheme) error) *k8sruntime.Scheme {
	return c5c3.ControllerScheme(addToScheme)
}
