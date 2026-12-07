// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the per-ControlPlane DB-credentials sub-reconciler
// reconcileDBCredentials and its
// pure builder/helpers. The slice is scoped to the ExternalSecret that
// materialises a per-ControlPlane service DB credential from OpenBao; the
// projected secretRef override is a later level and is NOT exercised
// here.
package controller

import (
	"context"
	"strings"
	"testing"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	esgenv1alpha1 "github.com/external-secrets/external-secrets/apis/generators/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// dbCredManagedControlPlane builds a managed-mode ControlPlane (Database.ClusterRef
// set) — the mode in which reconcileDBCredentials projects the per-CP DB-credential
// ExternalSecret.
func dbCredManagedControlPlane() *c5c3v1alpha1.ControlPlane {
	return &c5c3v1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "controlplane",
			Namespace:  "openstack",
			Generation: 1,
			UID:        types.UID("cp-uid"),
		},
		Spec: c5c3v1alpha1.ControlPlaneSpec{
			Infrastructure: &c5c3v1alpha1.InfrastructureSpec{
				Database: commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"},
					Database:   "keystone",
				},
			},
		},
	}
}

// placedKeystoneControlPlane places Keystone — and with it every store, credential
// and backing service that follows the service — in a namespace of its own on a
// target cluster, while the ControlPlane CR itself stays at home. It is the
// fixture the per-namespace ensembles of this package's sub-reconcilers are
// exercised against.
func placedKeystoneControlPlane(targetCluster string) *c5c3v1alpha1.ControlPlane {
	cp := dbCredManagedControlPlane()
	cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{
		Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{
			Name:      "identity",
			Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
		},
		TargetClusterRef: &commonv1.TargetClusterRefSpec{Name: targetCluster},
	}
	return cp
}

// dbCredBrownfieldControlPlane builds a brownfield-mode ControlPlane: the user
// supplies their own DB connection (Host set, ClusterRef nil), so the operator
// must NOT project an ExternalSecret (scenario: brownfield early-exit).
func dbCredBrownfieldControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := dbCredManagedControlPlane()
	cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{
		Host:     "db.example.com",
		Database: "keystone",
	}
	return cp
}

// getDBCredES fetches the projected DB-credential ExternalSecret at its derived
// name/namespace.
func getDBCredES(t *testing.T, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane) (*esov1.ExternalSecret, error) {
	t.Helper()
	es := &esov1.ExternalSecret{}
	err := r.Get(context.Background(),
		types.NamespacedName{Namespace: childNamespace(cp), Name: dbCredentialSecretName(cp)}, es)
	return es, err
}

// openBaoClusterStoreName aliases the shared ClusterSecretStore name
// (secrets.OpenBaoClusterStoreName) for the ClusterSecretStore fixtures in
// this package's tests.
const openBaoClusterStoreName = secrets.OpenBaoClusterStoreName

// readyClusterSecretStore returns the OpenBao-backed ClusterSecretStore with a
// Ready status condition so IsClusterSecretStoreReady reports the store ready
// without an ESO controller in the fake client. Seed it whenever a managed-mode
// sub-reconciler must pass its ClusterSecretStore gate (#476).
func readyClusterSecretStore() *esov1.ClusterSecretStore {
	return &esov1.ClusterSecretStore{
		ObjectMeta: metav1.ObjectMeta{Name: openBaoClusterStoreName},
		Status: esov1.SecretStoreStatus{
			Conditions: []esov1.SecretStoreStatusCondition{
				{Type: esov1.SecretStoreReady, Status: corev1.ConditionTrue},
			},
		},
	}
}

// readyDBCredES builds a Ready DB-credential ExternalSecret at the derived
// name/namespace (Dynamic default shape), so WaitForExternalSecret reports Ready
// without an ESO controller in the fake client.
func readyDBCredES(cp *c5c3v1alpha1.ControlPlane) *esov1.ExternalSecret {
	es := dbCredentialGeneratorExternalSecret(keystoneDBCredentialTarget(cp))
	es.Status = esov1.ExternalSecretStatus{
		Conditions: []esov1.ExternalSecretStatusCondition{
			{Type: esov1.ExternalSecretReady, Status: corev1.ConditionTrue},
		},
	}
	return es
}

// getVDS fetches the projected VaultDynamicSecret generator.
func getVDS(t *testing.T, r *ControlPlaneReconciler, cp *c5c3v1alpha1.ControlPlane) (*esgenv1alpha1.VaultDynamicSecret, error) {
	t.Helper()
	vds := &esgenv1alpha1.VaultDynamicSecret{}
	err := r.Get(context.Background(),
		types.NamespacedName{Namespace: childNamespace(cp), Name: dbCredentialSecretName(cp)}, vds)
	return vds, err
}

// TestReconcileDBCredentials_Managed_ProjectsDynamicObjects a managed CP (default
// Dynamic mode) drives reconcileDBCredentials to project the generator-backed
// ExternalSecret (DataFrom.GeneratorRef, no static Data), the VaultDynamicSecret
// generator, the ServiceAccount, and the mTLS client Certificate — all
// owner-referenced to the ControlPlane.
func TestReconcileDBCredentials_Managed_ProjectsDynamicObjects(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	// No Ready status on the freshly-created ES, so the call requeues with
	// DBCredentialsReady=False — that is expected here; we assert the shapes.
	if _, err := r.reconcileDBCredentials(context.Background(), cp); err != nil {
		t.Fatalf("reconcileDBCredentials: %v", err)
	}

	// ExternalSecret: generator-backed, no static KV Data.
	es, err := getDBCredES(t, r, cp)
	g.Expect(err).NotTo(HaveOccurred(), "operator must create the DB-credential ExternalSecret")
	g.Expect(es.Spec.Data).To(BeEmpty(), "Dynamic ExternalSecret must carry no static Data refs")
	g.Expect(es.Spec.SecretStoreRef.Name).To(BeEmpty(), "generator-backed ExternalSecret must not reference a SecretStore")
	g.Expect(es.Spec.DataFrom).To(HaveLen(1))
	g.Expect(es.Spec.DataFrom[0].SourceRef).NotTo(BeNil())
	g.Expect(es.Spec.DataFrom[0].SourceRef.GeneratorRef).NotTo(BeNil())
	g.Expect(es.Spec.DataFrom[0].SourceRef.GeneratorRef.Kind).To(Equal("VaultDynamicSecret"))
	g.Expect(es.Spec.DataFrom[0].SourceRef.GeneratorRef.Name).To(Equal(dbCredentialSecretName(cp)))
	g.Expect(metav1.GetControllerOf(es)).NotTo(BeNil())

	// VaultDynamicSecret: reads the per-tenant creds path, authenticates via the
	// per-CP SA and mTLS client cert (all same-namespace refs).
	vds, err := getVDS(t, r, cp)
	g.Expect(err).NotTo(HaveOccurred(), "operator must create the VaultDynamicSecret generator")
	g.Expect(vds.Spec.Path).To(Equal(dbDynamicCredsPathFor(cp)))
	g.Expect(vds.Spec.Method).To(Equal("GET"))
	g.Expect(vds.Spec.Provider).NotTo(BeNil())
	g.Expect(vds.Spec.Provider.Server).To(Equal(openBaoDefaultServer))
	g.Expect(vds.Spec.Provider.Version).To(Equal(esov1.VaultKVStoreV2),
		"version must be set explicitly — no omitempty, so \"\" fails the CRD enum")
	g.Expect(vds.Spec.Provider.Auth.Kubernetes.Path).To(Equal(openBaoDefaultKubernetesMount))
	g.Expect(vds.Spec.Provider.Auth.Kubernetes.Role).To(Equal(dbDynamicVaultRole))
	g.Expect(vds.Spec.Provider.Auth.Kubernetes.ServiceAccountRef.Name).To(Equal(dbCredentialServiceAccountName))
	g.Expect(vds.Spec.Provider.CAProvider.Name).To(Equal(dbCredentialClientCertName(cp)))
	g.Expect(vds.Spec.Provider.CAProvider.Key).To(Equal("ca.crt"))
	g.Expect(vds.Spec.Provider.ClientTLS.CertSecretRef.Name).To(Equal(dbCredentialClientCertName(cp)))
	g.Expect(vds.Spec.Provider.ClientTLS.KeySecretRef.Name).To(Equal(dbCredentialClientCertName(cp)))
	g.Expect(metav1.GetControllerOf(vds)).NotTo(BeNil())

	// ServiceAccount exists and is owner-referenced.
	sa := &corev1.ServiceAccount{}
	g.Expect(r.Get(context.Background(),
		types.NamespacedName{Namespace: childNamespace(cp), Name: dbCredentialServiceAccountName}, sa)).To(Succeed())
	g.Expect(metav1.GetControllerOf(sa)).NotTo(BeNil())

	// Certificate (unstructured) exists with the client-auth usage.
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(certificateGVK)
	g.Expect(r.Get(context.Background(),
		types.NamespacedName{Namespace: childNamespace(cp), Name: dbCredentialClientCertName(cp)}, cert)).To(Succeed())
	issuer, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name")
	g.Expect(issuer).To(Equal(openBaoCAIssuerName))
	g.Expect(metav1.GetControllerOf(cert)).NotTo(BeNil())
	commonName, _, _ := unstructured.NestedString(cert.Object, "spec", "commonName")
	g.Expect(commonName).To(Equal("controlplane-keystone-db-openbao-client.openstack.svc"),
		"a commonName that fits keeps its full form, so no existing Certificate is re-issued")
}

// TestReconcileDBCredentials_LongNamespace_CommonNameFitsCertManagersCap pins the
// plane e2e-controlplane applies in a chainsaw namespace: "controlplane" in
// "chainsaw-internal-coyote" makes "<cert>.<namespace>.svc" 68 bytes, which
// cert-manager's webhook refuses, so DBCredentialsReady parked on GeneratorError.
func TestReconcileDBCredentials_LongNamespace_CommonNameFitsCertManagersCap(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	cp.Namespace = "chainsaw-internal-coyote"
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	if _, err := r.reconcileDBCredentials(context.Background(), cp); err != nil {
		t.Fatalf("reconcileDBCredentials: %v", err)
	}

	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(certificateGVK)
	g.Expect(r.Get(context.Background(),
		types.NamespacedName{Namespace: childNamespace(cp), Name: dbCredentialClientCertName(cp)}, cert)).To(Succeed())
	commonName, _, _ := unstructured.NestedString(cert.Object, "spec", "commonName")
	g.Expect(len(commonName)).To(BeNumerically("<=", maxCommonNameBytes))
	g.Expect(commonName).To(Equal("controlplane-keystone-db-openbao-client.chainsaw-internal-coyote"))
}

// TestClientCertCommonName covers the cut: a commonName that fits is left alone,
// a longer one is cut to cert-manager's 64 bytes, and a cut that would end on a
// separator drops it.
func TestClientCertCommonName(t *testing.T) {
	for name, tc := range map[string]struct {
		cert, namespace, want string
	}{
		"fits": {
			cert: "cp-keystone-db-openbao-client", namespace: "openstack",
			want: "cp-keystone-db-openbao-client.openstack.svc",
		},
		"exactly 64 bytes": {
			cert: "controlplane-keystone-db-openbao-client", namespace: "chainsaw-coyote-hare",
			want: "controlplane-keystone-db-openbao-client.chainsaw-coyote-hare.svc",
		},
		"too long": {
			cert: "controlplane-keystone-db-openbao-client", namespace: "chainsaw-internal-coyote",
			want: "controlplane-keystone-db-openbao-client.chainsaw-internal-coyote",
		},
		"cut on a separator": {
			cert: strings.Repeat("n", 63), namespace: "openstack",
			want: strings.Repeat("n", 63),
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got := clientCertCommonName(tc.cert, tc.namespace)
			g.Expect(got).To(Equal(tc.want))
			g.Expect(len(got)).To(BeNumerically("<=", maxCommonNameBytes))
		})
	}
}

// TestReconcileDBCredentials_Static_ProjectsKVExternalSecret verifies the Static
// opt-out projects the stage-(a) KV-backed ExternalSecret (username/password Data
// from the per-CP KV path) and projects no VaultDynamicSecret generator.
// readyTenantSecretStore builds a Ready namespaced SecretStore in the given
// namespace, optionally carrying a Vault provider with a custom server and
// kubernetes-auth mount so openBaoConnectionFor can read them.
func readyTenantSecretStore(name, namespace, server, mount string) *esov1.SecretStore {
	store := &esov1.SecretStore{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Status: esov1.SecretStoreStatus{
			Conditions: []esov1.SecretStoreStatusCondition{
				{Type: esov1.SecretStoreReady, Status: corev1.ConditionTrue},
			},
		},
	}
	if server != "" || mount != "" {
		store.Spec.Provider = &esov1.SecretStoreProvider{
			Vault: &esov1.VaultProvider{
				Server: server,
				Auth: &esov1.VaultAuth{
					Kubernetes: &esov1.VaultKubernetesAuth{Path: mount},
				},
			},
		}
	}
	return store
}

// TestOpenBaoConnection_ReadsFromNamespacedStore verifies openBaoConnectionFor
// resolves the ControlPlane's selected namespaced SecretStore (in the child
// namespace) and copies its Vault server/mount, rather than the cluster store.
func TestOpenBaoConnection_ReadsFromNamespacedStore(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	cp.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced, Name: "openbao-tenant-store",
	}
	store := readyTenantSecretStore("openbao-tenant-store", childNamespace(cp),
		"https://openbao.tenant.svc:8200", "kubernetes/tenant")
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, store).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	server, mount := openBaoConnectionFor(context.Background(), r.Client, cp.Namespace, effectiveControlPlaneStoreRef(cp))
	g.Expect(server).To(Equal("https://openbao.tenant.svc:8200"))
	g.Expect(mount).To(Equal("kubernetes/tenant"))
}

// TestOpenBaoConnection_FallsBackToDefaultsWhenStoreMissing verifies the
// documented fallbacks when the selected namespaced store is absent.
func TestOpenBaoConnection_FallsBackToDefaultsWhenStoreMissing(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	cp.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced, Name: "openbao-tenant-store",
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	server, mount := openBaoConnectionFor(context.Background(), r.Client, cp.Namespace, effectiveControlPlaneStoreRef(cp))
	g.Expect(server).To(Equal(openBaoDefaultServer))
	g.Expect(mount).To(Equal(openBaoDefaultKubernetesMount))
}

// TestOpenBaoConnectionFor_ReadsTheStoreOfTheGivenNamespace verifies the free
// form resolves a namespaced store in the namespace it is handed and the
// cluster store by name.
func TestOpenBaoConnectionFor_ReadsTheStoreOfTheGivenNamespace(t *testing.T) {
	g := NewGomegaWithT(t)

	store := readyTenantSecretStore("openbao-tenant-store", "tenant-ns",
		"https://openbao.tenant.svc:8200", "kubernetes/tenant")
	c := fake.NewClientBuilder().WithScheme(korcTestScheme(t)).WithObjects(store).Build()
	ref := commonv1.SecretStoreRefSpec{Kind: commonv1.SecretStoreKindNamespaced, Name: "openbao-tenant-store"}

	server, mount := openBaoConnectionFor(context.Background(), c, "tenant-ns", ref)
	g.Expect(server).To(Equal("https://openbao.tenant.svc:8200"))
	g.Expect(mount).To(Equal("kubernetes/tenant"))

	server, mount = openBaoConnectionFor(context.Background(), c, "other-ns", ref)
	g.Expect(server).To(Equal(openBaoDefaultServer), "a store of another namespace is not read")
	g.Expect(mount).To(Equal(openBaoDefaultKubernetesMount))
}

// TestDBCredentialGeneratorExternalSecret_TargetLabels pins that the built-in
// targets render no target template, so their projected ExternalSecrets do not
// change, and that a target with labels renders them in a template that keeps
// the generator's keys.
func TestDBCredentialGeneratorExternalSecret_TargetLabels(t *testing.T) {
	g := NewGomegaWithT(t)

	builtin := dbCredentialGeneratorExternalSecret(keystoneDBCredentialTarget(dbCredManagedControlPlane()))
	g.Expect(builtin.Spec.Target.Template).To(BeNil())

	labels := map[string]string{"c5c3.io/mariadbdatabase-name": "app", "c5c3.io/mariadbdatabase-cluster": ""}
	labelled := dbCredentialGeneratorExternalSecret(dbCredentialTarget{
		namespace: "default", secretName: "app-0011aabb-database-credentials", targetLabels: labels,
	})
	g.Expect(labelled.Spec.Target.Template).NotTo(BeNil())
	g.Expect(labelled.Spec.Target.Template.Metadata.Labels).To(Equal(labels))
	g.Expect(labelled.Spec.Target.Template.MergePolicy).To(Equal(esov1.MergePolicyMerge))
	g.Expect(labelled.Spec.Target.Template.Data).To(BeEmpty())
	g.Expect(labelled.Spec.Target.Name).To(Equal("app-0011aabb-database-credentials"))
	g.Expect(labelled.Spec.RefreshInterval.Duration).To(Equal(dbCredentialRefreshInterval))
}

func TestReconcileDBCredentials_Static_ProjectsKVExternalSecret(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	cp.Spec.Infrastructure.Database.CredentialsMode = commonv1.CredentialsModeStatic
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	if _, err := r.reconcileDBCredentials(context.Background(), cp); err != nil {
		t.Fatalf("reconcileDBCredentials: %v", err)
	}

	es, err := getDBCredES(t, r, cp)
	g.Expect(err).NotTo(HaveOccurred())
	// A nil secretStoreRef now defaults to the operator-provisioned per-tenant
	// namespaced store, not the shared cluster store.
	g.Expect(es.Spec.SecretStoreRef.Kind).To(Equal("SecretStore"))
	g.Expect(es.Spec.SecretStoreRef.Name).To(Equal("openbao-tenant-store"))
	g.Expect(es.Spec.DataFrom).To(BeEmpty(), "Static ExternalSecret must not use a generator")
	g.Expect(es.Spec.Data).To(HaveLen(2))
	g.Expect(es.Spec.Data[0].RemoteRef.Key).To(Equal(dbCredentialRemoteKeyFor(cp)))

	// No VaultDynamicSecret generator in Static mode.
	_, vdsErr := getVDS(t, r, cp)
	g.Expect(apierrors.IsNotFound(vdsErr)).To(BeTrue(), "Static mode must not project a VaultDynamicSecret")
}

// TestReconcileDBCredentials_StaticAfterDynamic_TearsDownGenerator verifies a
// Dynamic→Static flip deletes the previously-projected VaultDynamicSecret so no
// live generator is orphaned.
func TestReconcileDBCredentials_StaticAfterDynamic_TearsDownGenerator(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	cp.Spec.Infrastructure.Database.CredentialsMode = commonv1.CredentialsModeStatic
	// Pre-seed a leftover VaultDynamicSecret from a prior Dynamic deployment,
	// carrying the ownership a live projection stamps — the teardown gates on it.
	leftover := dbCredentialVaultDynamicSecret(keystoneDBCredentialTarget(cp), openBaoDefaultServer, openBaoDefaultKubernetesMount)
	g.Expect(claimChildOwnership(localWriter(), cp, leftover, s)).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp), leftover).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	if _, err := r.reconcileDBCredentials(context.Background(), cp); err != nil {
		t.Fatalf("reconcileDBCredentials: %v", err)
	}

	_, vdsErr := getVDS(t, r, cp)
	g.Expect(apierrors.IsNotFound(vdsErr)).To(BeTrue(), "Static flip must delete the leftover VaultDynamicSecret")
}

// TestReconcileDBCredentials_NotReady_SetsConditionFalseAndRequeues while the projected ExternalSecret has not synced, the sub-reconciler
// requeues and reports DBCredentialsReady=False with the waiting reason.
func TestReconcileDBCredentials_NotReady_SetsConditionFalseAndRequeues(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileDBCredentials(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(BeNumerically(">", 0), "must requeue while DB credential ES is not Ready")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDBCredentialSecret"))
}

// TestReconcileDBCredentials_Ready_SetsConditionTrue once the
// projected ExternalSecret reports Ready, DBCredentialsReady flips True and the
// sub-reconciler stops requeuing.
func TestReconcileDBCredentials_Ready_SetsConditionTrue(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp), readyDBCredES(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileDBCredentials(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}), "ready DB credential must not requeue")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("DBCredentialsReady"))
}

// TestReconcileDBCredentials_Brownfield_NoExternalSecret_ReadyTrue a
// brownfield CP supplies its own DB credential, so the operator projects NO
// ExternalSecret and reports DBCredentialsReady=True immediately with no requeue.
func TestReconcileDBCredentials_Brownfield_NoExternalSecret_ReadyTrue(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredBrownfieldControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileDBCredentials(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}), "brownfield must not requeue")

	_, getErr := getDBCredES(t, r, cp)
	g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(),
		"brownfield must NOT project a DB-credential ExternalSecret")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
}

// TestReconcileDBCredentials_StoreNotReady_SetsConditionFalse (#476): when the
// OpenBao-backed ClusterSecretStore is not Ready (here: absent), the managed-mode
// sub-reconciler flips DBCredentialsReady=False with reason SecretStoreNotReady
// and requeues, instead of leaving a stale Ready=True between resyncs. No
// ExternalSecret is projected while the store is unreachable.
func TestReconcileDBCredentials_StoreNotReady_SetsConditionFalse(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	// No ClusterSecretStore seeded => IsClusterSecretStoreReady reports not ready.
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileDBCredentials(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(BeNumerically(">", 0), "must requeue while the store is not ready")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("SecretStoreNotReady"))

	// No ExternalSecret may be projected while the store is unreachable.
	_, getErr := getDBCredES(t, r, cp)
	g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(),
		"no DB-credential ExternalSecret may be created while the store is not ready")
}

// TestDBCredentialRemoteKeyFor_And_SecretName_DistinctPerControlPlane
// the OpenBao remote key is scoped by both Namespace and Name, and the secret name
// is derived from keystoneName, so two ControlPlanes never resolve to the same
// OpenBao path or materialised Secret.
func TestDBCredentialRemoteKeyFor_And_SecretName_DistinctPerControlPlane(t *testing.T) {
	g := NewGomegaWithT(t)

	cpFor := func(name, ns string) *c5c3v1alpha1.ControlPlane {
		return &c5c3v1alpha1.ControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		}
	}

	// (a) Same Name in distinct namespaces → distinct remote keys.
	g.Expect(dbCredentialRemoteKeyFor(cpFor("cp", "ns-a"))).
		To(Equal("openstack/keystone/ns-a/cp/db"))
	g.Expect(dbCredentialRemoteKeyFor(cpFor("cp", "ns-b"))).
		To(Equal("openstack/keystone/ns-b/cp/db"))
	g.Expect(dbCredentialRemoteKeyFor(cpFor("cp", "ns-a"))).
		NotTo(Equal(dbCredentialRemoteKeyFor(cpFor("cp", "ns-b"))))

	// (b) Distinct Names in the same namespace → distinct secret names.
	g.Expect(dbCredentialSecretName(cpFor("cp-a", "openstack"))).
		To(Equal("cp-a-keystone-db-credentials"))
	g.Expect(dbCredentialSecretName(cpFor("cp-b", "openstack"))).
		To(Equal("cp-b-keystone-db-credentials"))
	g.Expect(dbCredentialSecretName(cpFor("cp-a", "openstack"))).
		NotTo(Equal(dbCredentialSecretName(cpFor("cp-b", "openstack"))))

	// (c) The canonical controlplane/openstack pair resolves to the documented
	// remote key and secret name.
	canonical := cpFor("controlplane", "openstack")
	g.Expect(dbCredentialRemoteKeyFor(canonical)).
		To(Equal("openstack/keystone/openstack/controlplane/db"))
	g.Expect(dbCredentialSecretName(canonical)).
		To(Equal("controlplane-keystone-db-credentials"))
}

// TestDBDynamicRoleFor_DistinctPerControlPlane backs AC 4 at the unit level: two
// ControlPlanes resolve to distinct per-tenant OpenBao roles and creds paths, so
// one tenant's revoke cannot affect another. The role-name derivation MUST stay
// in sync with setup-database-tenant.sh.
func TestDBDynamicRoleFor_DistinctPerControlPlane(t *testing.T) {
	g := NewGomegaWithT(t)

	cpFor := func(name, ns string) *c5c3v1alpha1.ControlPlane {
		return &c5c3v1alpha1.ControlPlane{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	}

	a := cpFor("cp", "tenant-a")
	b := cpFor("cp", "tenant-b")
	g.Expect(dbDynamicRoleFor(a)).To(Equal("keystone-tenant-a"))
	g.Expect(dbDynamicRoleFor(b)).To(Equal("keystone-tenant-b"))
	g.Expect(dbDynamicRoleFor(a)).NotTo(Equal(dbDynamicRoleFor(b)))

	g.Expect(dbDynamicCredsPathFor(a)).To(Equal("database/mariadb/creds/keystone-tenant-a"))
	g.Expect(dbDynamicCredsPathFor(b)).To(Equal("database/mariadb/creds/keystone-tenant-b"))
	g.Expect(dbDynamicCredsPathFor(a)).NotTo(Equal(dbDynamicCredsPathFor(b)))

	// Regression: keying on the namespace alone is collision-free. The former
	// hyphen-joined <namespace>-<name> derivation flattened distinct ControlPlanes
	// to the same role — ns=a-b/name=c and ns=a/name=b-c both produced
	// keystone-a-b-c, so onboarding the second silently overwrote the first
	// tenant's connection config and role. Namespace-only keying keeps them
	// distinct (namespaces are cluster-unique).
	collideX := cpFor("c", "a-b")
	collideY := cpFor("b-c", "a")
	g.Expect(dbDynamicRoleFor(collideX)).NotTo(Equal(dbDynamicRoleFor(collideY)))
	g.Expect(dbDynamicCredsPathFor(collideX)).NotTo(Equal(dbDynamicCredsPathFor(collideY)))
}

// dbCredExternalControlPlane builds an External-mode ControlPlane: no
// spec.infrastructure block at all, so there is no database — managed OR
// brownfield — to issue credentials for.
func dbCredExternalControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := dbCredManagedControlPlane()
	cp.Spec.Infrastructure = nil
	cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{
		Mode:     c5c3v1alpha1.KeystoneModeExternal,
		External: &c5c3v1alpha1.ExternalKeystoneSpec{AuthURL: "https://keystone.example.com/v3"},
	}
	return cp
}

// TestReconcileDBCredentials_ExternalMode_NoProjection_ReadyTrue asserts the
// External-mode short-circuit reports ExternallyManaged and projects nothing.
// No ClusterSecretStore is seeded into the fake client: were the store gate still
// consulted, reconcileDBCredentials would flip the condition to
// SecretStoreNotReady and requeue, so the assertions below double as proof that
// External mode never touches OpenBao/ESO.
func TestReconcileDBCredentials_ExternalMode_NoProjection_ReadyTrue(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredExternalControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileDBCredentials(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}), "the External short-circuit must not requeue")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonExternallyManaged))
	g.Expect(cond.Message).To(ContainSubstring("https://keystone.example.com/v3"))

	_, getErr := getDBCredES(t, r, cp)
	g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(),
		"External mode must NOT project a DB-credential ExternalSecret")
	_, vdsErr := getVDS(t, r, cp)
	g.Expect(apierrors.IsNotFound(vdsErr)).To(BeTrue(),
		"External mode must NOT project a VaultDynamicSecret generator")
}

// TestReconcileDBCredentials_BrownfieldStillReportsBrownfieldReason pins that the
// External short-circuit did not swallow the brownfield one: a brownfield
// *database* under a managed Keystone keeps its own documented reason, which is a
// different operator situation from "no database at all".
func TestReconcileDBCredentials_BrownfieldStillReportsBrownfieldReason(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredBrownfieldControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileDBCredentials(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal("BrownfieldUserSuppliedCredential"))
	g.Expect(cond.Reason).NotTo(Equal(conditionReasonExternallyManaged),
		"a brownfield database is not an externally-managed identity plane")
}

// dbCredDedicatedControlPlane builds a ControlPlane whose Keystone service took a
// DEDICATED managed database. The shared block stays managed, so the test proves
// the credential decision follows the EFFECTIVE database rather than the shared
// one.
func dbCredDedicatedControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := dbCredManagedControlPlane()
	cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{
		DedicatedBackingServices: &c5c3v1alpha1.KeystoneDedicatedBackingServicesSpec{
			Database: &commonv1.DatabaseSpec{
				ClusterRef:      &corev1.LocalObjectReference{Name: "controlplane-keystone-db"},
				CredentialsMode: commonv1.CredentialsModeStatic,
				Database:        "keystone",
				SecretRef:       commonv1.SecretRefSpec{Name: "keystone-db"},
			},
		},
	}
	return cp
}

// TestReconcileDBCredentials_DedicatedManaged_ProjectsStaticExternalSecret pins
// the one credential constraint a dedicated database carries: the OpenBao
// database engine is bootstrapped once per namespace against the SHARED cluster,
// so a dedicated instance has no engine role to draw from and takes the STATIC
// branch. The generator objects a Dynamic projection would create (the
// VaultDynamicSecret, its ServiceAccount) must be provably absent — a projected
// generator would sit forever on an ExternalSecret that can never sync.
func TestReconcileDBCredentials_DedicatedManaged_ProjectsStaticExternalSecret(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredDedicatedControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	if _, err := r.reconcileDBCredentials(context.Background(), cp); err != nil {
		t.Fatalf("reconcileDBCredentials: %v", err)
	}

	es, err := getDBCredES(t, r, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(es.Spec.DataFrom).To(BeEmpty(),
		"a dedicated database must not draw from an engine generator")
	g.Expect(es.Spec.Data).To(HaveLen(2))
	g.Expect(es.Spec.Data[0].RemoteRef.Key).To(Equal(dbCredentialRemoteKeyFor(cp)),
		"the Static credential is read from the per-ControlPlane KV path")

	_, vdsErr := getVDS(t, r, cp)
	g.Expect(apierrors.IsNotFound(vdsErr)).To(BeTrue(),
		"a dedicated database must not project a VaultDynamicSecret generator")

	sa := &corev1.ServiceAccount{}
	saErr := r.Get(context.Background(), types.NamespacedName{
		Namespace: childNamespace(cp), Name: dbCredentialServiceAccountName,
	}, sa)
	g.Expect(apierrors.IsNotFound(saErr)).To(BeTrue(),
		"a dedicated database must not project the generator's ServiceAccount")
}

// TestReconcileDBCredentials_StaticNotReady_NamesTheUnseededKVPath pins what the
// condition must TELL the operator while the Static ExternalSecret has not synced.
// The KV path it reads is seeded by neither the operator nor the bootstrap (the
// per-ControlPlane static seed was retired when managed mode moved to
// engine-issued credentials), so an unsynced Static ExternalSecret is, in the
// common case, a missing manual seed and not a transient ESO lag — and a dedicated
// managed database lands on Static without the user ever asking for it. A generic
// "not yet Ready" would leave them staring at a ControlPlane that can never reach
// Ready with no hint why, so the message must name the exact path to seed.
func TestReconcileDBCredentials_StaticNotReady_NamesTheUnseededKVPath(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredDedicatedControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileDBCredentials(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(BeNumerically(">", 0))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDBCredentialSecret"))
	g.Expect(cond.Message).To(ContainSubstring(dbCredentialRemoteKeyFor(cp)),
		"the condition must name the KV path the Static credential has to be seeded at")
	g.Expect(cond.Message).To(ContainSubstring("seed"),
		"the condition must say the credential has to be seeded out-of-band")

	// The Dynamic default mints its credential from the engine, so it carries no
	// seeding requirement and must not inherit the Static message.
	shared := dbCredManagedControlPlane()
	sharedClient := fake.NewClientBuilder().WithScheme(s).
		WithObjects(shared, readyClusterSecretStore(), readyTenantStoreFor(shared)).Build()
	sharedR := &ControlPlaneReconciler{Client: sharedClient, Scheme: s}
	_, err = sharedR.reconcileDBCredentials(context.Background(), shared)
	g.Expect(err).NotTo(HaveOccurred())

	sharedCond := conditions.GetCondition(shared.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(sharedCond).NotTo(BeNil())
	g.Expect(sharedCond.Message).NotTo(ContainSubstring("seed"),
		"an engine-issued credential has nothing to seed")
}

// TestReconcileDBCredentials_KeystoneOverrideStatic_TearsDownGenerator pins the
// per-service override: services.keystone.databaseCredentialsMode: Static opts
// Keystone out of the shared Dynamic default, so the sub-reconciler projects the
// stage-(a) KV-backed ExternalSecret and tears down any leftover generator.
func TestReconcileDBCredentials_KeystoneOverrideStatic_TearsDownGenerator(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	// The shared database defaults to Dynamic; the per-service override opts out.
	cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{
		DatabaseCredentialsMode: commonv1.CredentialsModeStatic,
	}
	g.Expect(dbCredentialsDynamicEnabled(cp)).To(BeFalse(),
		"a Static per-service override must resolve to Static even on a Dynamic-default shared database")

	// Pre-seed a leftover generator from a prior Dynamic deployment, carrying the
	// ownership a live projection stamps — the teardown gates on it.
	leftover := dbCredentialVaultDynamicSecret(keystoneDBCredentialTarget(cp), openBaoDefaultServer, openBaoDefaultKubernetesMount)
	g.Expect(claimChildOwnership(localWriter(), cp, leftover, s)).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp), leftover).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	if _, err := r.reconcileDBCredentials(context.Background(), cp); err != nil {
		t.Fatalf("reconcileDBCredentials: %v", err)
	}

	es, err := getDBCredES(t, r, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(es.Spec.DataFrom).To(BeEmpty(), "the override Static branch must project the KV ExternalSecret")
	g.Expect(es.Spec.Data).To(HaveLen(2))
	g.Expect(es.Spec.Data[0].RemoteRef.Key).To(Equal(dbCredentialRemoteKeyFor(cp)))

	_, vdsErr := getVDS(t, r, cp)
	g.Expect(apierrors.IsNotFound(vdsErr)).To(BeTrue(),
		"the override Static branch must tear down the leftover VaultDynamicSecret")
}

// TestReconcileDBCredentials_KeystoneOverrideDynamic_WinsOverSharedStatic is the
// mirror: a Dynamic per-service override wins over a shared credentialsMode:
// Static, so Keystone gets the generator-backed ExternalSecret while the shared
// default would have projected the KV one.
func TestReconcileDBCredentials_KeystoneOverrideDynamic_WinsOverSharedStatic(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	cp.Spec.Infrastructure.Database.CredentialsMode = commonv1.CredentialsModeStatic
	cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{
		DatabaseCredentialsMode: commonv1.CredentialsModeDynamic,
	}
	g.Expect(dbCredentialsDynamicEnabled(cp)).To(BeTrue(),
		"a Dynamic per-service override must win over a shared Static mode")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	if _, err := r.reconcileDBCredentials(context.Background(), cp); err != nil {
		t.Fatalf("reconcileDBCredentials: %v", err)
	}

	es, err := getDBCredES(t, r, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(es.Spec.DataFrom).To(HaveLen(1),
		"the override Dynamic branch must project the generator-backed ExternalSecret")
	g.Expect(es.Spec.Data).To(BeEmpty(), "the override Dynamic ExternalSecret carries no static Data")

	vds, vdsErr := getVDS(t, r, cp)
	g.Expect(vdsErr).NotTo(HaveOccurred(),
		"the override Dynamic branch must project a VaultDynamicSecret generator")
	g.Expect(vds.Spec.Path).To(Equal(dbDynamicCredsPathFor(cp)))
}

// TestReconcileDBCredentials_DedicatedManagedIsStaticEvenWhenModeBypassed is the
// fail-safe twin: the validating webhook rejects credentialsMode Dynamic on a
// dedicated database, but a webhook-bypassed CR (direct etcd write) must still
// fall closed onto Static rather than projecting a generator that could never
// sync.
func TestReconcileDBCredentials_DedicatedManagedIsStaticEvenWhenModeBypassed(t *testing.T) {
	g := NewGomegaWithT(t)

	cp := dbCredDedicatedControlPlane()
	cp.Spec.Services.Keystone.DedicatedBackingServices.Database.CredentialsMode = commonv1.CredentialsModeDynamic

	g.Expect(dbCredentialsDynamicEnabled(cp)).To(BeFalse(),
		"a dedicated database is never Dynamic, even with the mode written directly into the spec")
}

// TestReconcileDBCredentials_DedicatedBrownfield_NoExternalSecret verifies a
// service pointed at an externally operated database of its own gets the same
// user-owned-credential contract a brownfield SHARED database does: nothing is
// projected, and the shared block's managed clusterRef does not drag the operator
// into owning a credential for a database it did not provision.
func TestReconcileDBCredentials_DedicatedBrownfield_NoExternalSecret(t *testing.T) {
	g := NewGomegaWithT(t)

	s := korcTestScheme(t)
	cp := dbCredDedicatedControlPlane()
	cp.Spec.Services.Keystone.DedicatedBackingServices.Database = &commonv1.DatabaseSpec{
		Host:      "keystone-db.example.com",
		Database:  "keystone",
		SecretRef: commonv1.SecretRefSpec{Name: "user-supplied-db-creds"},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(), readyTenantStoreFor(cp)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	result, err := r.reconcileDBCredentials(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}), "a brownfield dedicated database must not requeue")

	_, getErr := getDBCredES(t, r, cp)
	g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(),
		"a brownfield dedicated database must NOT project a DB-credential ExternalSecret")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("BrownfieldUserSuppliedCredential"))
}

// --- per-service namespaces (issue #646) ---

// TestDBCredentialKeys_FollowTheKeystoneNamespace pins the re-keying of the two
// OpenBao handles. The engine role name and the static KV path are keyed on the
// KEYSTONE service namespace, because that is where the database lives, where the
// generator's ServiceAccount authenticates from, and what the templated
// keystone-db-dynamic policy grants: keying them on the ControlPlane's namespace
// would put the role outside the policy's reach.
func TestDBCredentialKeys_FollowTheKeystoneNamespace(t *testing.T) {
	g := NewGomegaWithT(t)

	cp := dbCredManagedControlPlane()
	g.Expect(dbDynamicRoleFor(cp)).To(Equal("keystone-openstack"),
		"an unassigned Keystone keeps today's role name")
	g.Expect(dbCredentialRemoteKeyFor(cp)).To(Equal("openstack/keystone/openstack/controlplane/db"))

	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "identity"},
		},
	}
	g.Expect(dbDynamicRoleFor(cp)).To(Equal("keystone-identity"))
	g.Expect(dbDynamicCredsPathFor(cp)).To(Equal("database/mariadb/creds/keystone-identity"))
	g.Expect(dbCredentialRemoteKeyFor(cp)).To(Equal("openstack/keystone/identity/controlplane/db"))
}

// TestReconcileDBCredentials_ProjectsIntoTheKeystoneNamespace verifies every
// dynamic-mode object lands beside the Keystone child — the ServiceAccount whose
// token OpenBao authenticates, the mTLS client Certificate, the generator, and the
// ExternalSecret — carrying the ownership labels rather than an owner reference.
func TestReconcileDBCredentials_ProjectsIntoTheKeystoneNamespace(t *testing.T) {
	g := NewGomegaWithT(t)
	s := korcTestScheme(t)
	cp := dbCredManagedControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{
				Name:      "identity",
				Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, readyClusterSecretStore(),
		readyTenantSecretStore(esoTenantStoreName, "identity", "", "")).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	if _, err := r.reconcileDBCredentials(context.Background(), cp); err != nil {
		t.Fatalf("reconcileDBCredentials: %v", err)
	}

	es := &esov1.ExternalSecret{}
	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Namespace: "identity", Name: dbCredentialSecretName(cp),
	}, es)).To(Succeed())
	g.Expect(es.OwnerReferences).To(BeEmpty())
	g.Expect(es.Labels).To(HaveKeyWithValue(controlPlaneNameLabel, "controlplane"))

	vds := &esgenv1alpha1.VaultDynamicSecret{}
	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Namespace: "identity", Name: dbCredentialSecretName(cp),
	}, vds)).To(Succeed())
	g.Expect(vds.Spec.Path).To(Equal("database/mariadb/creds/keystone-identity"))

	sa := &corev1.ServiceAccount{}
	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Namespace: "identity", Name: dbCredentialServiceAccountName,
	}, sa)).To(Succeed(), "the generator's SA must authenticate from the namespace the policy grants")

	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(certificateGVK)
	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Namespace: "identity", Name: dbCredentialClientCertName(cp),
	}, cert)).To(Succeed())

	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Namespace: "openstack", Name: dbCredentialSecretName(cp),
	}, &esov1.ExternalSecret{})).NotTo(Succeed(),
		"nothing may be left in the ControlPlane's namespace")
}

// --- per-service target clusters: the credential material follows the service ---

// TestReconcileDBCredentials_PlacedQuartetLandsOnTheTarget verifies the dynamic
// quartet of a placed Keystone is projected onto ITS cluster — that is where the
// ESO that runs the generator and the cert-manager that issues its client
// certificate are — and that the store gate in front of it is answered from the
// same cluster, since the tenant store lives beside the material it delivers.
func TestReconcileDBCredentials_PlacedQuartetLandsOnTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := korcTestScheme(t)
	cp := placedKeystoneControlPlane("remote-a")
	target := keystoneDBCredentialTarget(cp)

	// The tenant store is Ready on the TARGET only: a gate still reading at home
	// would never pass here.
	remote := fake.NewClientBuilder().WithScheme(s).
		WithObjects(readyTenantSecretStore(esoTenantStoreName, "identity", "", "")).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: remote},
	}

	res, err := r.reconcileDBCredentials(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(dbCredentialsRequeueAfter), "the ExternalSecret has not synced yet")

	sa := &corev1.ServiceAccount{}
	g.Expect(remote.Get(ctx, types.NamespacedName{Namespace: "identity", Name: target.saName}, sa)).To(Succeed())
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(certificateGVK)
	g.Expect(remote.Get(ctx, types.NamespacedName{Namespace: "identity", Name: target.certName}, cert)).To(Succeed())
	vds := &esgenv1alpha1.VaultDynamicSecret{}
	g.Expect(remote.Get(ctx, types.NamespacedName{Namespace: "identity", Name: target.secretName}, vds)).To(Succeed())
	es := &esov1.ExternalSecret{}
	g.Expect(remote.Get(ctx, types.NamespacedName{Namespace: "identity", Name: target.secretName}, es)).To(Succeed())

	for _, obj := range []client.Object{sa, cert, vds, es} {
		g.Expect(obj.GetLabels()).To(Equal(remoteChildLabels(cp)), "%T must carry the full remote claim", obj)
		g.Expect(obj.GetOwnerReferences()).To(BeEmpty(),
			"%T must carry no owner reference on the target cluster", obj)
	}

	g.Expect(r.Client.Get(ctx, types.NamespacedName{Namespace: "identity", Name: target.secretName},
		&esov1.ExternalSecret{})).NotTo(Succeed(), "placed credential material must not be projected at home as well")
}

// TestReconcileDBCredentials_ReadyReadsTheExternalSecretFromTheTarget verifies the
// wait behind the projection reads the ExternalSecret from the cluster it was
// applied to. The ExternalSecret exists only there, so a wait still reading at
// home would park DBCredentialsReady on WaitingForDBCredentialSecret forever.
func TestReconcileDBCredentials_ReadyReadsTheExternalSecretFromTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := korcTestScheme(t)
	cp := placedKeystoneControlPlane("remote-a")

	// A synced ExternalSecret the operator wrote there on an earlier pass, so it
	// carries the remote claim and is not refused as a foreign object.
	synced := readyDBCredES(cp)
	synced.Labels = remoteChildLabels(cp)
	remote := fake.NewClientBuilder().WithScheme(s).
		WithObjects(readyTenantSecretStore(esoTenantStoreName, "identity", "", ""), synced).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: remote},
	}

	res, err := r.reconcileDBCredentials(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("DBCredentialsReady"))
}

// TestReconcileDBCredentials_UnresolvableTargetProjectsNothing covers the cluster
// that does not resolve: the pass parks on the shared reason before the store gate
// runs, and nothing is written on either cluster.
func TestReconcileDBCredentials_UnresolvableTargetProjectsNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := korcTestScheme(t)
	cp := placedKeystoneControlPlane("remote-a")

	remote := fake.NewClientBuilder().WithScheme(s).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: remote, err: mcruntime.ErrClusterNotFound},
	}

	res, err := r.reconcileDBCredentials(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred(), "an unregistered cluster is a state to wait out, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(dbCredentialsRequeueAfter))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	for name, c := range map[string]client.Client{"management": r.Client, "target": remote} {
		var generators esgenv1alpha1.VaultDynamicSecretList
		g.Expect(c.List(ctx, &generators)).To(Succeed())
		g.Expect(generators.Items).To(BeEmpty(), "no generator may be projected on the %s cluster", name)

		var externalSecrets esov1.ExternalSecretList
		g.Expect(c.List(ctx, &externalSecrets)).To(Succeed())
		g.Expect(externalSecrets.Items).To(BeEmpty(), "no ExternalSecret may be projected on the %s cluster", name)
	}
}

// placedServiceControlPlane places one keystone-independent service in a namespace
// of its own on a target cluster, and returns the ControlPlane together with that
// service's DB-credential target.
func placedServiceControlPlane(service, namespace, targetCluster string) (
	*c5c3v1alpha1.ControlPlane, dbCredentialTarget,
) {
	cp := dbCredManagedControlPlane()
	ns := &c5c3v1alpha1.ServiceNamespaceSpec{
		Name:      namespace,
		Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	ref := &commonv1.TargetClusterRefSpec{Name: targetCluster}
	switch service {
	case "Glance":
		cp.Spec.Services.Glance = &c5c3v1alpha1.ServiceGlanceSpec{Namespace: ns, TargetClusterRef: ref}
		return cp, glanceDBCredentialTarget(cp)
	case "Placement":
		cp.Spec.Services.Placement = &c5c3v1alpha1.ServicePlacementSpec{Namespace: ns, TargetClusterRef: ref}
		return cp, placementDBCredentialTarget(cp)
	default:
		cp.Spec.Services.Barbican = &c5c3v1alpha1.ServiceBarbicanSpec{Namespace: ns, TargetClusterRef: ref}
		return cp, barbicanDBCredentialTarget(cp)
	}
}

// TestEnsureServiceDBCredential_UnresolvableTargetHaltsOnTheServiceCondition
// verifies the shared helper reports a resolution failure on the CALLER's
// condition — the one an operator reads that service's state from — rather than on
// a condition shared with Keystone's own credential concern, and that it halts
// before writing anything.
func TestEnsureServiceDBCredential_UnresolvableTargetHaltsOnTheServiceCondition(t *testing.T) {
	tests := []struct {
		service       string
		namespace     string
		conditionType string
	}{
		{service: "Glance", namespace: "images", conditionType: conditionTypeGlanceReady},
		{service: "Placement", namespace: "placement", conditionType: conditionTypePlacementReady},
		{service: "Barbican", namespace: "key-manager", conditionType: conditionTypeBarbicanReady},
	}

	for _, tc := range tests {
		t.Run(tc.service, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			s := korcTestScheme(t)
			cp, target := placedServiceControlPlane(tc.service, tc.namespace, "remote-a")

			remote := fake.NewClientBuilder().WithScheme(s).Build()
			r := &ControlPlaneReconciler{
				Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
				Scheme:   s,
				Resolver: &childrenResolver{children: remote, err: mcruntime.ErrClusterNotFound},
			}

			res, halt, err := r.ensureServiceDBCredential(ctx, cp, target, true, tc.service, tc.conditionType)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(halt).To(BeTrue(), "the caller must stop rather than project a child without its credential")
			g.Expect(res.RequeueAfter).To(Equal(dbCredentialsRequeueAfter))

			cond := conditions.GetCondition(cp.Status.Conditions, tc.conditionType)
			g.Expect(cond).NotTo(BeNil(), "the failure must be reported on the caller's own condition")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
			g.Expect(cond.Message).To(ContainSubstring("cluster not found"))
			g.Expect(conditions.GetCondition(cp.Status.Conditions, conditionTypeDBCredentialsReady)).To(BeNil(),
				"Keystone's own credential condition must be left alone")

			for name, c := range map[string]client.Client{"management": r.Client, "target": remote} {
				var generators esgenv1alpha1.VaultDynamicSecretList
				g.Expect(c.List(ctx, &generators)).To(Succeed())
				g.Expect(generators.Items).To(BeEmpty(), "no generator may be projected on the %s cluster", name)
			}
		})
	}
}

// TestEnsureServiceDBCredential_PlacedCredentialRoundTripsOnTheTarget walks the
// whole Dynamic gate for a placed service: the quartet is projected on the target,
// and both gates behind it — the ExternalSecret's Ready and the engine-issued
// username in the materialised Secret — are answered from that cluster. The
// waiting reason while the Secret is absent is the one it always was.
func TestEnsureServiceDBCredential_PlacedCredentialRoundTripsOnTheTarget(t *testing.T) {
	ctx := context.Background()
	cp, target := placedServiceControlPlane("Glance", "images", "remote-a")

	// A synced ExternalSecret the operator wrote to the target on an earlier pass.
	syncedES := func() *esov1.ExternalSecret {
		es := dbCredentialGeneratorExternalSecret(target)
		es.Labels = remoteChildLabels(cp)
		es.Status = esov1.ExternalSecretStatus{
			Conditions: []esov1.ExternalSecretStatusCondition{
				{Type: esov1.ExternalSecretReady, Status: corev1.ConditionTrue},
			},
		}
		return es
	}

	t.Run("no materialised Secret yet", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := korcTestScheme(t)
		remote := fake.NewClientBuilder().WithScheme(s).WithObjects(syncedES()).Build()
		r := &ControlPlaneReconciler{
			Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp.DeepCopy()).Build(),
			Scheme:   s,
			Resolver: &childrenResolver{children: remote},
		}

		res, halt, err := r.ensureServiceDBCredential(ctx, cp, target, true, "Glance", conditionTypeGlanceReady)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeTrue())
		g.Expect(res.RequeueAfter).To(Equal(dbCredentialsRequeueAfter))
		g.Expect(conditions.GetCondition(cp.Status.Conditions, conditionTypeGlanceReady).Reason).
			To(Equal("WaitingForGlanceDBCredential"), "an absent credential keeps the reason it always had")

		// The quartet is on the target, claimed in full.
		vds := &esgenv1alpha1.VaultDynamicSecret{}
		g.Expect(remote.Get(ctx, types.NamespacedName{Namespace: "images", Name: target.secretName}, vds)).To(Succeed())
		g.Expect(vds.Labels).To(Equal(remoteChildLabels(cp)))
		g.Expect(vds.OwnerReferences).To(BeEmpty())
	})

	t.Run("engine-issued username on the target", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := korcTestScheme(t)
		materialised := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "images", Name: target.secretName},
			Data:       map[string][]byte{"username": []byte("v-glance-images-abc-1700000000")},
		}
		remote := fake.NewClientBuilder().WithScheme(s).WithObjects(syncedES(), materialised).Build()
		r := &ControlPlaneReconciler{
			Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp.DeepCopy()).Build(),
			Scheme:   s,
			Resolver: &childrenResolver{children: remote},
		}

		res, halt, err := r.ensureServiceDBCredential(ctx, cp, target, true, "Glance", conditionTypeGlanceReady)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(halt).To(BeFalse(), "an engine-issued credential on the target must release the projection")
		g.Expect(res.IsZero()).To(BeTrue())
	})
}

// TestSingleDBCredentialTargets pins the target each single-database service
// builds, co-located and in a namespace of its own: the qualifier its messages
// open with (Glance and Placement keep their trailing space), the ServiceAccount
// and auth role setup-auth.sh binds, the object names tracking the projected
// child, and the engine role and KV path setup-database-tenant.sh and a Static
// deployment use. Keystone and Nova build theirs by hand and are pinned in
// TestDBCredentialKeys_FollowTheKeystoneNamespace and
// TestNovaDBDynamicKeys_FollowTheNovaNamespace.
func TestSingleDBCredentialTargets(t *testing.T) {
	g := NewGomegaWithT(t)
	ns := &c5c3v1alpha1.ServiceNamespaceSpec{Name: "svc"}
	assigned := dbCredManagedControlPlane()
	assigned.Spec.Services.Glance = &c5c3v1alpha1.ServiceGlanceSpec{Namespace: ns}
	assigned.Spec.Services.Placement = &c5c3v1alpha1.ServicePlacementSpec{Namespace: ns}
	assigned.Spec.Services.Barbican = &c5c3v1alpha1.ServiceBarbicanSpec{Namespace: ns}
	assigned.Spec.Services.Neutron = &c5c3v1alpha1.ServiceNeutronSpec{Namespace: ns}
	assigned.Spec.Services.Cinder = &c5c3v1alpha1.ServiceCinderSpec{Namespace: ns}

	for _, tc := range []struct {
		service, qualifier string
		build              func(*c5c3v1alpha1.ControlPlane) dbCredentialTarget
	}{
		{"glance", "Glance ", glanceDBCredentialTarget},
		{"placement", "Placement ", placementDBCredentialTarget},
		{"barbican", "Barbican", barbicanDBCredentialTarget},
		{"neutron", "Neutron", neutronDBCredentialTarget},
		{"cinder", "Cinder", cinderDBCredentialTarget},
	} {
		for namespace, cp := range map[string]*c5c3v1alpha1.ControlPlane{"openstack": dbCredManagedControlPlane(), "svc": assigned} {
			s := tc.service
			g.Expect(tc.build(cp)).To(Equal(dbCredentialTarget{
				qualifier:  tc.qualifier,
				namespace:  namespace,
				secretName: "controlplane-" + s + "-db-credentials",
				certName:   "controlplane-" + s + "-db-openbao-client",
				saName:     s + "-db-creds",
				vaultRole:  s + "-db",
				credsPath:  "database/mariadb/creds/" + s + "-" + namespace,
				kvPath:     "openstack/" + s + "/" + namespace + "/controlplane/db",
				storeRef:   effectiveControlPlaneStoreRef(cp),
			}), "%s in namespace %s", s, namespace)
		}
	}
}
