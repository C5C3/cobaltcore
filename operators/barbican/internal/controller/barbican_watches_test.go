// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the Barbican watch mappers. These plain handler.MapFunc
// closures are exercised directly against a pre-indexed fake client, mirroring
// glance_watches_test.go.
package controller

import (
	"context"
	"fmt"
	"testing"

	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/internal/common/watch"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// namedSecret returns a bare Secret object for a watch event (no data needed —
// the mappers key off the name and namespace only).
func namedSecret(name string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}}
}

// --- secretToBarbicanWithStoresMapper ---

func TestSecretToBarbicanWithStoresMapper_BarbicanReferencedSecret(t *testing.T) {
	g := NewGomegaWithT(t)

	c := barbicanFakeClientBuilder(testBarbican()).Build()
	mapper := secretToBarbicanWithStoresMapper(c)

	// spec.serviceUser.secretRef.name of test-barbican.
	reqs := mapper(context.Background(), namedSecret("barbican-service-user"))
	g.Expect(reqs).To(ConsistOf(barbicanRequest))

	// spec.database.secretRef.name of test-barbican.
	reqs = mapper(context.Background(), namedSecret("barbican-db"))
	g.Expect(reqs).To(ConsistOf(barbicanRequest))
}

func TestSecretToBarbicanWithStoresMapper_StoreSecretWakesParentBarbican(t *testing.T) {
	g := NewGomegaWithT(t)

	store := testBrownfieldStore()
	store.Spec.OpenBao.Server.CABundleSecretRef = &barbicanv1alpha1.SecretNameRefSpec{Name: "brownfield-ca"}
	c := barbicanFakeClientBuilder(testBarbican(), store).Build()
	mapper := secretToBarbicanWithStoresMapper(c)

	// Both the AppRole credentials and the trust bundle are referenced only by
	// the store, so only the store leg produces the request — for the store's
	// parent Barbican.
	g.Expect(mapper(context.Background(), namedSecret("brownfield-approle"))).To(ConsistOf(barbicanRequest))
	g.Expect(mapper(context.Background(), namedSecret("brownfield-ca"))).To(ConsistOf(barbicanRequest))
}

func TestSecretToBarbicanWithStoresMapper_UnionsAndDeduplicates(t *testing.T) {
	g := NewGomegaWithT(t)

	// A Secret referenced by BOTH the Barbican spec (serviceUser) and a store
	// attached to that same Barbican must yield exactly one request.
	store := testBrownfieldStore()
	store.Spec.OpenBao.Server.CredentialsSecretRef.Name = "barbican-service-user"
	c := barbicanFakeClientBuilder(testBarbican(), store).Build()

	reqs := secretToBarbicanWithStoresMapper(c)(context.Background(), namedSecret("barbican-service-user"))
	g.Expect(reqs).To(ConsistOf(barbicanRequest))
}

func TestSecretToBarbicanWithStoresMapper_UnreferencedSecretEnqueuesNothing(t *testing.T) {
	g := NewGomegaWithT(t)

	c := barbicanFakeClientBuilder(testBarbican(), testBrownfieldStore()).Build()
	reqs := secretToBarbicanWithStoresMapper(c)(context.Background(), namedSecret("unrelated"))
	g.Expect(reqs).To(BeEmpty())
}

func TestSecretToBarbicanWithStoresMapper_StoreListErrorKeepsBaseResults(t *testing.T) {
	g := NewGomegaWithT(t)

	c := barbicanFakeClientBuilder(testBarbican(), testBrownfieldStore()).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*barbicanv1alpha1.BarbicanSecretStoreList); ok {
					return fmt.Errorf("simulated list error")
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()

	// The store leg logs and drops out; the Barbican name index still resolves.
	reqs := secretToBarbicanWithStoresMapper(c)(context.Background(), namedSecret("barbican-db"))
	g.Expect(reqs).To(ConsistOf(barbicanRequest))

	// With only the failing leg able to match, nothing is enqueued.
	reqs = secretToBarbicanWithStoresMapper(c)(context.Background(), namedSecret("brownfield-approle"))
	g.Expect(reqs).To(BeEmpty())
}

// --- barbicanSecretStoreToBarbicanMapper ---

func TestBarbicanSecretStoreToBarbicanMapper_EnqueuesParent(t *testing.T) {
	g := NewGomegaWithT(t)
	mapper := barbicanSecretStoreToBarbicanMapper()

	g.Expect(mapper(context.Background(), testManagedStore())).To(ConsistOf(barbicanRequest))

	// An empty barbicanRef (bypassed admission) enqueues nothing rather than a
	// request with an empty name.
	empty := testManagedStore()
	empty.Spec.BarbicanRef.Name = ""
	g.Expect(mapper(context.Background(), empty)).To(BeEmpty())

	// An event for an unrelated kind maps to nothing.
	g.Expect(mapper(context.Background(), namedSecret("brownfield-approle"))).To(BeEmpty())
}

// --- mariaDBToBarbicanMapper ---

func TestMariaDBToBarbicanMapper_EnqueuesReferencingBarbicans(t *testing.T) {
	g := NewGomegaWithT(t)

	managed := testBarbican()
	managed.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "openstack-db"}
	// A brownfield Barbican addresses its database by host, so no cluster event
	// can match it.
	brownfield := testBarbican()
	brownfield.Name = "other-barbican"
	c := barbicanFakeClientBuilder(managed, brownfield).Build()

	mariadb := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: testNamespace},
	}
	g.Expect(mariaDBToBarbicanMapper(c)(context.Background(), mariadb)).To(ConsistOf(barbicanRequest))

	// A cluster nothing references enqueues nothing.
	unrelated := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated-db", Namespace: testNamespace},
	}
	g.Expect(mariaDBToBarbicanMapper(c)(context.Background(), unrelated)).To(BeEmpty())
}

// --- maxScaleToBarbicanMapper ---

// TestMaxScaleToBarbicanMapper_EnqueuesTheCRsOfItsMariaDB verifies a MaxScale
// event enqueues the Barbicans whose clusterRef names the MariaDB the
// MaxScale's spec.mariaDbRef names, and nothing for a MaxScale of another
// MariaDB or one without mariaDbRef.
func TestMaxScaleToBarbicanMapper_EnqueuesTheCRsOfItsMariaDB(t *testing.T) {
	g := NewGomegaWithT(t)

	managed := testBarbican()
	managed.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "openstack-db"}
	brownfield := testBarbican()
	brownfield.Name = "other-barbican"
	elsewhere := testBarbican()
	elsewhere.Name = "elsewhere-barbican"
	elsewhere.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "another-db"}
	mapper := maxScaleToBarbicanMapper(barbicanFakeClientBuilder(managed, brownfield, elsewhere).Build())

	g.Expect(mapper(context.Background(), maxScaleOf(testNamespace, "openstack-db"))).To(ConsistOf(barbicanRequest))
	g.Expect(mapper(context.Background(), maxScaleOf(testNamespace, "unrelated-db"))).To(BeEmpty())
	g.Expect(mapper(context.Background(), maxScaleOf(testNamespace, ""))).To(BeEmpty(),
		"a MaxScale without mariaDbRef concerns no Barbican")
}

// maxScaleOf returns a MaxScale in namespace whose spec.mariaDbRef names
// mariaDB; an empty mariaDB leaves the reference unset.
func maxScaleOf(namespace, mariaDB string) *mariadbv1alpha1.MaxScale {
	mxs := &mariadbv1alpha1.MaxScale{ObjectMeta: metav1.ObjectMeta{Name: "openstack-db-maxscale", Namespace: namespace}}
	if mariaDB != "" {
		mxs.Spec.MariaDBRef = &mariadbv1alpha1.MariaDBRef{ObjectReference: mariadbv1alpha1.ObjectReference{Name: mariaDB}}
	}
	return mxs
}

// --- esoStoreToBarbicanMapper ---

func TestEsoStoreToBarbicanMapper_ClusterStoreWakesDefaultingBarbicans(t *testing.T) {
	g := NewGomegaWithT(t)

	// test-barbican omits spec.secretStoreRef, so it resolves to the shared
	// cluster store; the pinned one must stay untouched.
	pinned := testBarbican()
	pinned.Name = "pinned-barbican"
	pinned.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced,
		Name: "tenant-store",
	}
	c := barbicanFakeClientBuilder(testBarbican(), pinned).Build()

	clusterStore := &esov1.ClusterSecretStore{ObjectMeta: metav1.ObjectMeta{Name: openBaoClusterStoreName}}
	reqs := esoStoreToBarbicanMapper(c, commonv1.SecretStoreKindCluster)(context.Background(), clusterStore)
	g.Expect(reqs).To(ConsistOf(barbicanRequest))

	// A cluster store no Barbican routes through enqueues nothing.
	foreign := &esov1.ClusterSecretStore{ObjectMeta: metav1.ObjectMeta{Name: "foreign-store"}}
	g.Expect(esoStoreToBarbicanMapper(c, commonv1.SecretStoreKindCluster)(context.Background(), foreign)).To(BeEmpty())
}

func TestEsoStoreToBarbicanMapper_NamespacedStoreWakesOnlyItsOwn(t *testing.T) {
	g := NewGomegaWithT(t)

	pinned := testBarbican()
	pinned.Name = "pinned-barbican"
	pinned.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced,
		Name: "tenant-store",
	}
	c := barbicanFakeClientBuilder(testBarbican(), pinned).Build()

	store := &esov1.SecretStore{ObjectMeta: metav1.ObjectMeta{Name: "tenant-store", Namespace: testNamespace}}
	reqs := esoStoreToBarbicanMapper(c, commonv1.SecretStoreKindNamespaced)(context.Background(), store)
	g.Expect(reqs).To(ConsistOf(reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: "pinned-barbican"},
	}))

	// The cluster-scoped registration ignores the namespaced store even under a
	// name collision: the kinds do not match.
	collision := &esov1.ClusterSecretStore{ObjectMeta: metav1.ObjectMeta{Name: "tenant-store"}}
	g.Expect(esoStoreToBarbicanMapper(c, commonv1.SecretStoreKindCluster)(context.Background(), collision)).To(BeEmpty())
}

// TestMemcachedToBarbicanMapper verifies a Memcached event enqueues exactly the
// Barbican CRs in its namespace whose spec.cache.clusterRef names it, and leaves
// brownfield caches, other namespaces and other names alone.
func TestMemcachedToBarbicanMapper(t *testing.T) {
	withCache := func(name, namespace string, spec commonv1.CacheSpec) *barbicanv1alpha1.Barbican {
		cr := testBarbican()
		cr.Name, cr.Namespace = name, namespace
		cr.Spec.Cache = spec
		return cr
	}
	managed := func(name string) commonv1.CacheSpec {
		return commonv1.CacheSpec{ClusterRef: &corev1.LocalObjectReference{Name: name}}
	}
	c := barbicanFakeClientBuilder(
		withCache("match", testNamespace, managed("mc")),
		withCache("brownfield", testNamespace, commonv1.CacheSpec{Servers: []string{"mc:11211"}}),
		withCache("other-ns", "elsewhere", managed("mc")),
		withCache("other-name", testNamespace, managed("other-mc")),
	).Build()
	mc := cache.NewMemcached()
	mc.SetNamespace(testNamespace)
	mc.SetName("mc")

	reqs := memcachedToBarbicanMapper(c)(context.Background(), mc)

	g := NewGomegaWithT(t)
	g.Expect(reqs).To(ConsistOf(reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: "match"},
	}))
}

// TestPolicyConfigMapToBarbicanMapper pins that a policy ConfigMap event wakes
// exactly the Barbican in its namespace that names it, so an idle Barbican
// picks up a policy edit or a restored ConfigMap.
func TestPolicyConfigMapToBarbicanMapper(t *testing.T) {
	withPolicy := func(name, namespace, configMap string) *barbicanv1alpha1.Barbican {
		cr := testBarbican()
		cr.Name, cr.Namespace = name, namespace
		cr.Spec.PolicyOverrides = &commonv1.PolicySpec{ConfigMapRef: &corev1.LocalObjectReference{Name: configMap}}
		return cr
	}
	c := barbicanFakeClientBuilder(
		withPolicy("match", testNamespace, "rules"),
		withPolicy("other-ns", "elsewhere", "rules"),
		withPolicy("other-name", testNamespace, "other-rules"),
		testBarbican(),
	).Build()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "rules", Namespace: testNamespace}}

	reqs := watch.PolicyConfigMapMapper[barbicanv1alpha1.BarbicanList](c)(context.Background(), cm)

	g := NewGomegaWithT(t)
	g.Expect(reqs).To(ConsistOf(reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: "match"},
	}))
}
