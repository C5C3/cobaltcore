// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the infrastructure sub-reconciler.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	"github.com/mariadb-operator/mariadb-operator/v26/pkg/environment"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// infraTestScheme returns a runtime.Scheme registering c5c3, client-go, and the
// mariadb-operator types. Unstructured objects (Memcached) need no registration.
func infraTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("adding client-go scheme: %v", err)
	}
	if err := c5c3v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("adding c5c3 scheme: %v", err)
	}
	if err := mariadbv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("adding mariadb scheme: %v", err)
	}
	return s
}

// managedInfraControlPlane builds a ControlPlane whose database and cache are in
// managed mode (ClusterRef set).
func managedInfraControlPlane() *c5c3v1alpha1.ControlPlane {
	return &c5c3v1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "cp",
			Namespace:  "default",
			Generation: 1,
			UID:        types.UID("cp-uid"),
		},
		Spec: c5c3v1alpha1.ControlPlaneSpec{
			OpenStackRelease: "2026.1",
			Region:           "RegionOne",
			Infrastructure: &c5c3v1alpha1.InfrastructureSpec{
				Database: commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"},
					Database:   "keystone",
					SecretRef:  commonv1.SecretRefSpec{Name: "keystone-db"},
				},
				Cache: commonv1.CacheSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-memcached"},
					Backend:    "dogpile.cache.pymemcache",
					Replicas:   3,
				},
			},
		},
	}
}

func TestReconcileInfrastructure_ManagedProjectsChildren(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	// MariaDB child: correct name + namespace.
	var mariadb mariadbv1alpha1.MariaDB
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name:      "openstack-db",
		Namespace: childNamespace(cp),
	}, &mariadb)).To(Succeed(), "MariaDB CR must be created in the openstack namespace")
	g.Expect(mariadb.Spec.Storage.Size).NotTo(BeNil(), "MariaDB must have a storage size (webhook requirement)")
	g.Expect(mariadb.Spec.Galera).NotTo(BeNil())
	g.Expect(mariadb.Spec.Galera.Enabled).To(BeTrue())
	g.Expect(mariadb.Spec.Galera.ReplicaThreads).To(Equal(int(c5c3v1alpha1.StandardDatabaseApplierThreads)),
		"a ControlPlane without spec.sizing resolves to Standard, and its Galera cluster runs Standard's applier threads")

	// MariaDB owner reference points at the ControlPlane.
	g.Expect(mariadb.OwnerReferences).To(HaveLen(1))
	g.Expect(mariadb.OwnerReferences[0].Name).To(Equal("cp"))
	g.Expect(mariadb.OwnerReferences[0].Kind).To(Equal("ControlPlane"))

	// Memcached child: unstructured GVK + name + replicas.
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name:      "openstack-memcached",
		Namespace: childNamespace(cp),
	}, u)).To(Succeed(), "Memcached CR must be created in the openstack namespace")
	g.Expect(u.GroupVersionKind()).To(Equal(cache.MemcachedGVK))

	replicas, found, err := unstructured.NestedInt64(u.Object, "spec", "replicas")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue(), "Memcached spec.replicas must be set")
	g.Expect(replicas).To(Equal(int64(3)))

	// Memcached owner reference points at the ControlPlane.
	g.Expect(u.GetOwnerReferences()).To(HaveLen(1))
	g.Expect(u.GetOwnerReferences()[0].Name).To(Equal("cp"))
}

func TestReconcileInfrastructure_ManagedRequeuesWhileNotReady(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	res, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	// Children freshly created, no Ready status yet -> requeue, condition False.
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
}

func TestReconcileInfrastructure_ManagedReadyWhenChildrenReady(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane()

	readyMariaDB := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: childNamespace(cp)},
		Status: mariadbv1alpha1.MariaDBStatus{
			Conditions: []metav1.Condition{{
				Type:               "Ready",
				Status:             metav1.ConditionTrue,
				Reason:             "Ready",
				Message:            "ready",
				LastTransitionTime: metav1.Now(),
			}},
		},
	}
	readyMemcached := &unstructured.Unstructured{}
	readyMemcached.SetGroupVersionKind(cache.MemcachedGVK)
	readyMemcached.SetName("openstack-memcached")
	readyMemcached.SetNamespace(childNamespace(cp))
	_ = unstructured.SetNestedSlice(readyMemcached.Object, []interface{}{
		map[string]interface{}{"type": "Ready", "status": "True"},
	}, "status", "conditions")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp, readyMariaDB, readyMemcached).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	res, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
}

// TestReconcileInfrastructure_ManagedAdoptsExistingWithoutMutating verifies the
// adoption-safe path: when a MariaDB / Memcached with the clusterRef name already
// exists (e.g. the infrastructure stack provisions "openstack-db" / "openstack-
// memcached" under the same name), reconcileInfrastructure adopts it as-is. It
// must NOT overwrite immutable storage fields (which the mariadb-operator webhook
// rejects) and must NOT claim GC ownership of a resource it did not create.
func TestReconcileInfrastructure_ManagedAdoptsExistingWithoutMutating(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane()

	existingSize := resource.MustParse("1Gi")
	existingMariaDB := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: childNamespace(cp)},
		Spec: mariadbv1alpha1.MariaDBSpec{
			Replicas: 1,
			Storage: mariadbv1alpha1.Storage{
				Size:             &existingSize,
				StorageClassName: "standard",
			},
			// The ControlPlane resolves to Standard, whose sizing names 4
			// applier threads; a foreign MariaDB keeps its own count.
			Galera: &mariadbv1alpha1.Galera{Enabled: true, GaleraSpec: mariadbv1alpha1.GaleraSpec{ReplicaThreads: 1}},
		},
	}
	existingMemcached := &unstructured.Unstructured{}
	existingMemcached.SetGroupVersionKind(cache.MemcachedGVK)
	existingMemcached.SetName("openstack-memcached")
	existingMemcached.SetNamespace(childNamespace(cp))
	_ = unstructured.SetNestedField(existingMemcached.Object, int64(1), "spec", "replicas")

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp, existingMariaDB, existingMemcached).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred(), "adopting pre-existing infra must not error")

	// MariaDB: immutable storage preserved, topology untouched, NOT adopted for GC.
	var mariadb mariadbv1alpha1.MariaDB
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-db", Namespace: childNamespace(cp),
	}, &mariadb)).To(Succeed())
	g.Expect(mariadb.Spec.Storage.StorageClassName).To(Equal("standard"),
		"existing storageClassName must be preserved (it is immutable)")
	g.Expect(mariadb.Spec.Replicas).To(Equal(int32(1)),
		"existing replica topology must be preserved, not reshaped to the projected default")
	g.Expect(mariadb.Spec.Galera.ReplicaThreads).To(Equal(1),
		"existing applier thread count must be preserved, not reshaped to Standard's")
	g.Expect(mariadb.OwnerReferences).To(BeEmpty(),
		"must not claim GC ownership of pre-existing infrastructure")

	// Memcached: replicas untouched, NOT adopted for GC.
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-memcached", Namespace: childNamespace(cp),
	}, u)).To(Succeed())
	replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
	g.Expect(replicas).To(Equal(int64(1)), "existing Memcached replicas must be preserved")
	g.Expect(u.GetOwnerReferences()).To(BeEmpty(),
		"must not claim GC ownership of pre-existing Memcached")
}

// TestEnsureMariaDB_OwnedReconcilesReplicas verifies the owner-aware path: a
// MariaDB this ControlPlane OWNS (created on an earlier pass) has its mutable
// projection — spec.replicas — reconciled back to the projected default when it
// has drifted, while its immutable storage is left untouched. This is what keeps
// a ControlPlane-owned database evolving with the projection without reshaping a
// pre-existing/adopted cluster (which the adoption test covers).
func TestEnsureMariaDB_OwnedReconcilesReplicas(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane()

	existingSize := resource.MustParse("100Gi")
	ownedMariaDB := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: childNamespace(cp)},
		Spec: mariadbv1alpha1.MariaDBSpec{
			Replicas: 1, // drifted below the projected default (infraMariaDBReplicasDefault)
			Storage: mariadbv1alpha1.Storage{
				Size:             &existingSize,
				StorageClassName: "standard",
			},
		},
	}
	// Mark the MariaDB as owned by this ControlPlane (controller owner reference).
	g.Expect(controllerutil.SetControllerReference(cp, ownedMariaDB, s)).To(Succeed())

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, ownedMariaDB).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, cp.KeystoneNamespace())
	g.Expect(err).NotTo(HaveOccurred())

	var mariadb mariadbv1alpha1.MariaDB
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-db", Namespace: childNamespace(cp),
	}, &mariadb)).To(Succeed())
	g.Expect(mariadb.Spec.Replicas).To(Equal(infraMariaDBReplicasDefault),
		"an owned MariaDB must have its replicas reconciled to the projected default")
	g.Expect(mariadb.Spec.Galera).NotTo(BeNil())
	g.Expect(mariadb.Spec.Galera.Enabled).To(BeTrue(),
		"the default 3-replica projection re-enables Galera on an owned MariaDB")
	g.Expect(mariadb.Spec.Storage.StorageClassName).To(Equal("standard"),
		"storage stays immutable even for an owned MariaDB")
}

// TestEnsureMariaDB_OwnedReconcilesGaleraState isolates the Galera-only drift
// case: an owned MariaDB already sits at the projected replica default, but its
// Galera flag has drifted off. ensureMariaDB must flip Galera back on without
// touching the (already-correct) replica count or the immutable storage, proving
// the update triggers on Galera drift alone and not only on a replica mismatch.
func TestEnsureMariaDB_OwnedReconcilesGaleraState(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane() // Database.Replicas defaults to infraMariaDBReplicasDefault

	existingSize := resource.MustParse("100Gi")
	ownedMariaDB := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: childNamespace(cp)},
		Spec: mariadbv1alpha1.MariaDBSpec{
			Replicas: infraMariaDBReplicasDefault,             // already at the projected default
			Galera:   &mariadbv1alpha1.Galera{Enabled: false}, // only Galera has drifted off
			Storage: mariadbv1alpha1.Storage{
				Size:             &existingSize,
				StorageClassName: "standard",
			},
		},
	}
	// Mark the MariaDB as owned by this ControlPlane (controller owner reference).
	g.Expect(controllerutil.SetControllerReference(cp, ownedMariaDB, s)).To(Succeed())

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, ownedMariaDB).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, cp.KeystoneNamespace())
	g.Expect(err).NotTo(HaveOccurred())

	var mariadb mariadbv1alpha1.MariaDB
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-db", Namespace: childNamespace(cp),
	}, &mariadb)).To(Succeed())
	g.Expect(mariadb.Spec.Replicas).To(Equal(infraMariaDBReplicasDefault),
		"replicas already at the default must stay unchanged when only Galera drifted")
	g.Expect(mariadb.Spec.Galera).NotTo(BeNil())
	g.Expect(mariadb.Spec.Galera.Enabled).To(BeTrue(),
		"ensureMariaDB must re-enable Galera when only the Galera flag has drifted on an owned MariaDB")
	g.Expect(mariadb.Spec.Storage.StorageClassName).To(Equal("standard"),
		"storage stays immutable while correcting Galera drift")
}

// TestEnsureMariaDB_ReplicasFromSpec verifies the fresh-create projection honours
// spec.infrastructure.database.replicas: a single replica yields a non-Galera
// MariaDB (so it schedules on a single-node kind), three replicas yield a Galera
// cluster, and a zero value (only reachable when CRD validation is bypassed) is
// floored to the default with Galera enabled. Storage is always the fixed size.
func TestEnsureMariaDB_ReplicasFromSpec(t *testing.T) {
	tests := []struct {
		name         string
		specReplicas int32
		wantReplicas int32
		wantGalera   bool
	}{
		{name: "single replica disables Galera", specReplicas: 1, wantReplicas: 1, wantGalera: false},
		{name: "three replicas enable Galera", specReplicas: 3, wantReplicas: 3, wantGalera: true},
		{name: "zero replicas floored to default", specReplicas: 0, wantReplicas: infraMariaDBReplicasDefault, wantGalera: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			s := infraTestScheme(t)
			cp := managedInfraControlPlane()
			cp.Spec.Infrastructure.Database.Replicas = tc.specReplicas
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, cp.KeystoneNamespace())
			g.Expect(err).NotTo(HaveOccurred())

			var mariadb mariadbv1alpha1.MariaDB
			g.Expect(c.Get(context.Background(), types.NamespacedName{
				Name: "openstack-db", Namespace: childNamespace(cp),
			}, &mariadb)).To(Succeed())
			g.Expect(mariadb.Spec.Replicas).To(Equal(tc.wantReplicas))
			g.Expect(mariadb.Spec.Galera).NotTo(BeNil())
			g.Expect(mariadb.Spec.Galera.Enabled).To(Equal(tc.wantGalera))
			g.Expect(mariadb.Spec.Storage.Size).NotTo(BeNil(),
				"storage size is fixed regardless of replica count")
		})
	}
}

// TestEnsureMariaDB_StorageSizeFromSpec verifies the fresh-create projection
// honours spec.infrastructure.database.storageSize: an explicit value is written
// to the owned MariaDB's spec.storage.size verbatim (so kind/CI can request a
// small test-sized volume), while an empty value (only reachable when the CRD
// default is bypassed, e.g. a fake-client build like this one) falls back to the
// production baseline default rather than a zero-sized volume the mariadb-operator
// would reject.
func TestEnsureMariaDB_StorageSizeFromSpec(t *testing.T) {
	tests := []struct {
		name        string
		specStorage string
		wantStorage string
	}{
		{name: "explicit small volume projected verbatim", specStorage: "512Mi", wantStorage: "512Mi"},
		{name: "explicit large volume projected verbatim", specStorage: "100Gi", wantStorage: "100Gi"},
		{name: "empty falls back to the baseline default", specStorage: "", wantStorage: infraMariaDBStorageSizeDefault},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			s := infraTestScheme(t)
			cp := managedInfraControlPlane()
			cp.Spec.Infrastructure.Database.StorageSize = tc.specStorage
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, cp.KeystoneNamespace())
			g.Expect(err).NotTo(HaveOccurred())

			var mariadb mariadbv1alpha1.MariaDB
			g.Expect(c.Get(context.Background(), types.NamespacedName{
				Name: "openstack-db", Namespace: childNamespace(cp),
			}, &mariadb)).To(Succeed())
			g.Expect(mariadb.Spec.Storage.Size).NotTo(BeNil())
			want := resource.MustParse(tc.wantStorage)
			g.Expect(mariadb.Spec.Storage.Size.Equal(want)).To(BeTrue(),
				"projected storage size %s must equal %s", mariadb.Spec.Storage.Size, tc.wantStorage)
		})
	}
}

// TestEnsureMemcached_OwnedReconcilesReplicas verifies the owner-aware path for
// Memcached: a Memcached this ControlPlane OWNS has spec.replicas reconciled to
// cp.Spec.Infrastructure.Cache.Replicas when they differ, so a ControlPlane spec
// change scales the owned cache instead of being ignored after first creation.
func TestEnsureMemcached_OwnedReconcilesReplicas(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane() // Cache.Replicas = 3

	ownedMemcached := &unstructured.Unstructured{}
	ownedMemcached.SetGroupVersionKind(cache.MemcachedGVK)
	ownedMemcached.SetName("openstack-memcached")
	ownedMemcached.SetNamespace(childNamespace(cp))
	_ = unstructured.SetNestedField(ownedMemcached.Object, int64(1), "spec", "replicas") // drifted
	g.Expect(controllerutil.SetControllerReference(cp, ownedMemcached, s)).To(Succeed())

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, ownedMemcached).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, cp.KeystoneNamespace())
	g.Expect(err).NotTo(HaveOccurred())

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-memcached", Namespace: childNamespace(cp),
	}, u)).To(Succeed())
	replicas, found, nerr := unstructured.NestedInt64(u.Object, "spec", "replicas")
	g.Expect(nerr).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())
	g.Expect(replicas).To(Equal(int64(3)),
		"an owned Memcached must have spec.replicas reconciled to the ControlPlane spec")
}

func TestReconcileInfrastructure_BrownfieldSkipsChildren(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := &c5c3v1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "cp", Namespace: "default", Generation: 1},
		Spec: c5c3v1alpha1.ControlPlaneSpec{
			OpenStackRelease: "2026.1",
			Infrastructure: &c5c3v1alpha1.InfrastructureSpec{
				Database: commonv1.DatabaseSpec{
					Host:      "db.example.com",
					Database:  "keystone",
					SecretRef: commonv1.SecretRefSpec{Name: "keystone-db"},
				},
				Cache: commonv1.CacheSpec{
					Servers: []string{"memcached.example.com:11211"},
					Backend: "dogpile.cache.pymemcache",
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	res, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	// No MariaDB child must exist.
	var mariadbList mariadbv1alpha1.MariaDBList
	g.Expect(c.List(context.Background(), &mariadbList)).To(Succeed())
	g.Expect(mariadbList.Items).To(BeEmpty(), "brownfield DB must not create a MariaDB CR")

	// No Memcached child must exist.
	memcachedList := &unstructured.UnstructuredList{}
	memcachedList.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(client.IgnoreNotFound(c.List(context.Background(), memcachedList))).To(Succeed())
	g.Expect(memcachedList.Items).To(BeEmpty(), "brownfield cache must not create a Memcached CR")

	// Nothing to provision -> InfrastructureReady True immediately.
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
}

// externalInfraControlPlane builds an External-mode ControlPlane: the identity
// plane is a pre-existing Keystone and there is NO spec.infrastructure block
// (the validating webhook forbids it in External mode).
func externalInfraControlPlane() *c5c3v1alpha1.ControlPlane {
	return &c5c3v1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "cp", Namespace: "default", Generation: 1},
		Spec: c5c3v1alpha1.ControlPlaneSpec{
			OpenStackRelease: "2026.1",
			Services: c5c3v1alpha1.ServicesSpec{
				Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
					Mode:     c5c3v1alpha1.KeystoneModeExternal,
					External: &c5c3v1alpha1.ExternalKeystoneSpec{AuthURL: "https://keystone.example.com/v3"},
				},
			},
		},
	}
}

// TestReconcileInfrastructure_ExternalModeReportsExternallyManaged asserts the
// External-mode short-circuit: InfrastructureReady=True with the dedicated
// ExternallyManaged reason, a message naming the external endpoint, no requeue,
// and provably zero backing-service children.
func TestReconcileInfrastructure_ExternalModeReportsExternallyManaged(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := externalInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	res, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}), "the External short-circuit must not requeue")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonExternallyManaged))
	g.Expect(cond.Message).To(ContainSubstring("https://keystone.example.com/v3"),
		"the ExternallyManaged message must name the external endpoint")

	// Absence of the managed children is the acceptance criterion, so assert it
	// explicitly rather than relying on the condition alone.
	var mariadbList mariadbv1alpha1.MariaDBList
	g.Expect(c.List(context.Background(), &mariadbList)).To(Succeed())
	g.Expect(mariadbList.Items).To(BeEmpty(), "External mode must not create a MariaDB CR")

	memcachedList := &unstructured.UnstructuredList{}
	memcachedList.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.List(context.Background(), memcachedList)).To(Succeed())
	g.Expect(memcachedList.Items).To(BeEmpty(), "External mode must not create a Memcached CR")
}

// TestReconcileInfrastructure_NilInfrastructureNonExternalFailsClosed covers the
// webhook-bypass edge path: a Managed CR whose spec.infrastructure was dropped
// must fail closed with a named reason rather than dereference the nil block or
// silently report Ready.
func TestReconcileInfrastructure_NilInfrastructureNonExternalFailsClosed(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Spec.Infrastructure = nil
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	res, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonInfrastructureNotConfigured))

	var mariadbList mariadbv1alpha1.MariaDBList
	g.Expect(c.List(context.Background(), &mariadbList)).To(Succeed())
	g.Expect(mariadbList.Items).To(BeEmpty())
}

// dedicatedInfraControlPlane keeps the managed shared block but opts BOTH services
// out of it: a dedicated database and cache for Keystone, a dedicated cache for
// Horizon. It is the opt-in shape the reconciler must provision, own, and gate
// readiness on — and, because nothing resolves to the shared block any more, the
// shape that must leave the shared instances unprovisioned.
func dedicatedInfraControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := managedInfraControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			DedicatedBackingServices: &c5c3v1alpha1.KeystoneDedicatedBackingServicesSpec{
				Database: &commonv1.DatabaseSpec{
					ClusterRef:      &corev1.LocalObjectReference{Name: "cp-keystone-db"},
					CredentialsMode: commonv1.CredentialsModeStatic,
					Database:        "keystone",
					SecretRef:       commonv1.SecretRefSpec{Name: "keystone-db"},
					Replicas:        1,
					StorageSize:     "512Mi",
				},
				Cache: &commonv1.CacheSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "cp-keystone-cache"},
					Backend:    commonv1.DefaultCacheBackend,
					Replicas:   1,
				},
			},
		},
		Horizon: &c5c3v1alpha1.ServiceHorizonSpec{
			DedicatedBackingServices: &c5c3v1alpha1.HorizonDedicatedBackingServicesSpec{
				Cache: &commonv1.CacheSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "cp-horizon-cache"},
					Backend:    commonv1.DefaultCacheBackend,
					Replicas:   2,
				},
			},
		},
	}
	return cp
}

// readyMemcached builds a Memcached child that already reports Ready, so a test
// can gate readiness on exactly the instances it wants still converging.
func readyMemcached(name, namespace string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cache.MemcachedGVK)
	u.SetName(name)
	u.SetNamespace(namespace)
	_ = unstructured.SetNestedSlice(u.Object, []interface{}{
		map[string]interface{}{"type": "Ready", "status": "True"},
	}, "status", "conditions")
	return u
}

// TestReconcileInfrastructure_DedicatedProjectsChildren verifies a service that
// opts into dedicated backing services gets its OWN MariaDB and Memcached
// children — provisioned and controller-OWNED exactly like a shared one (the
// owner reference is what tears them down with the ControlPlane) — with the
// topology and volume size taken from the DEDICATED spec, not the shared one.
//
// The fixture opts BOTH services out of BOTH shared instances, so the shared
// block has no consumer left: nothing resolves to it, so nothing is provisioned
// for it (see TestReconcileInfrastructure_SkipsSharedInstancesNoServiceResolvesTo).
func TestReconcileInfrastructure_DedicatedProjectsChildren(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := dedicatedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	// Keystone's dedicated MariaDB: sized from the dedicated spec (1 replica, no
	// Galera, 512Mi) — independently of the shared cluster's 3-replica default.
	var dedicatedDB mariadbv1alpha1.MariaDB
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "cp-keystone-db", Namespace: childNamespace(cp),
	}, &dedicatedDB)).To(Succeed(), "the dedicated MariaDB must be provisioned")
	g.Expect(dedicatedDB.Spec.Replicas).To(Equal(int32(1)))
	g.Expect(dedicatedDB.Spec.Galera).NotTo(BeNil())
	g.Expect(dedicatedDB.Spec.Galera.Enabled).To(BeFalse(),
		"a single-replica dedicated database must not enable Galera")
	g.Expect(dedicatedDB.Spec.Storage.Size).NotTo(BeNil())
	g.Expect(dedicatedDB.Spec.Storage.Size.Equal(resource.MustParse("512Mi"))).To(BeTrue(),
		"the dedicated volume size must come from the dedicated spec, not the shared one")
	g.Expect(metav1.IsControlledBy(&dedicatedDB, cp)).To(BeTrue(),
		"the dedicated MariaDB must be controller-owned so it is torn down with the ControlPlane")

	// Each service's dedicated cache gets its own Memcached, owned, at its own
	// replica count.
	for _, tc := range []struct {
		name     string
		replicas int64
	}{
		{name: "cp-keystone-cache", replicas: 1},
		{name: "cp-horizon-cache", replicas: 2},
	} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(cache.MemcachedGVK)
		g.Expect(c.Get(context.Background(), types.NamespacedName{
			Name: tc.name, Namespace: childNamespace(cp),
		}, u)).To(Succeed(), "Memcached %q must be provisioned", tc.name)
		replicas, found, nerr := unstructured.NestedInt64(u.Object, "spec", "replicas")
		g.Expect(nerr).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(replicas).To(Equal(tc.replicas), "Memcached %q replica count", tc.name)
		g.Expect(u.GetOwnerReferences()).NotTo(BeEmpty(), "Memcached %q must be owned", tc.name)
	}
}

// TestReconcileInfrastructure_SizingApplierThreadsReachEveryGaleraChild pins
// the path from spec.sizing to the Galera children: a ControlPlane whose sizing
// names 8 applier threads gets 8 on the shared cluster and on a dedicated
// 3-replica database alike.
func TestReconcileInfrastructure_SizingApplierThreadsReachEveryGaleraChild(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Spec.Sizing = &c5c3v1alpha1.ControlPlaneSizingSpec{SizingSpec: c5c3v1alpha1.SizingSpec{
		Database: &c5c3v1alpha1.DatabaseSizingSpec{ApplierThreads: ptr.To[int32](8)},
	}}
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Glance: &c5c3v1alpha1.ServiceGlanceSpec{
			DedicatedBackingServices: &c5c3v1alpha1.GlanceDedicatedBackingServicesSpec{
				Database: &commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "cp-glance-db"},
					Database:   "glance",
					SecretRef:  commonv1.SecretRefSpec{Name: "glance-db"},
					Replicas:   3,
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	for _, name := range []string{"openstack-db", "cp-glance-db"} {
		var mariadb mariadbv1alpha1.MariaDB
		g.Expect(c.Get(context.Background(), types.NamespacedName{
			Name: name, Namespace: childNamespace(cp),
		}, &mariadb)).To(Succeed(), "MariaDB %q must be provisioned", name)
		g.Expect(mariadb.Spec.Galera).NotTo(BeNil(), "MariaDB %q", name)
		g.Expect(mariadb.Spec.Galera.Enabled).To(BeTrue(), "MariaDB %q runs 3 replicas, so Galera", name)
		g.Expect(mariadb.Spec.Galera.ReplicaThreads).To(Equal(8),
			"MariaDB %q must run the applier threads of spec.sizing.database", name)
	}
}

// TestReconcileInfrastructure_CacheAvailabilityFollowsEachInstanceCount pins
// that the cache availability is resolved per instance, on the count that
// instance runs: a Minimal ControlPlane that raises cache.replicas to 3 gives
// the shared cache, which declares no count, soft anti-affinity and a budget,
// while a dedicated cache that declares 1 gets neither.
func TestReconcileInfrastructure_CacheAvailabilityFollowsEachInstanceCount(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := dedicatedInfraControlPlane()
	// Keystone is back on the shared cache; Horizon keeps a dedicated one.
	cp.Spec.Services.Keystone.DedicatedBackingServices.Cache = nil
	cp.Spec.Services.Horizon.DedicatedBackingServices.Cache.Replicas = 1
	cp.Spec.Infrastructure.Cache.Replicas = 0
	cp.Spec.Sizing = &c5c3v1alpha1.ControlPlaneSizingSpec{
		Profile:    c5c3v1alpha1.SizingProfileMinimal,
		SizingSpec: c5c3v1alpha1.SizingSpec{Cache: &c5c3v1alpha1.CacheSizingSpec{Replicas: ptr.To[int32](3)}},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	for _, tc := range []struct {
		name     string
		replicas int64
		wantHA   map[string]interface{}
	}{
		{name: "openstack-memcached", replicas: 3, wantHA: wantMemcachedHA("soft", 1)},
		{name: "cp-horizon-cache", replicas: 1},
	} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(cache.MemcachedGVK)
		g.Expect(c.Get(context.Background(), types.NamespacedName{
			Name: tc.name, Namespace: childNamespace(cp),
		}, u)).To(Succeed(), "Memcached %q must be provisioned", tc.name)
		replicas, _, nerr := unstructured.NestedInt64(u.Object, "spec", "replicas")
		g.Expect(nerr).NotTo(HaveOccurred())
		g.Expect(replicas).To(Equal(tc.replicas), "Memcached %q replica count", tc.name)
		ha, found, nerr := unstructured.NestedMap(u.Object, "spec", "highAvailability")
		g.Expect(nerr).NotTo(HaveOccurred())
		if tc.wantHA == nil {
			g.Expect(found).To(BeFalse(), "Memcached %q must carry no spec.highAvailability, got %v", tc.name, ha)
			continue
		}
		g.Expect(ha).To(Equal(tc.wantHA), "Memcached %q spec.highAvailability", tc.name)
	}
}

// TestReconcileInfrastructure_SkipsSharedInstancesNoServiceResolvesTo pins the
// consumer-driven provisioning rule: a MANAGED shared instance every service has
// opted out of has no consumer, so it is not provisioned and does not gate
// readiness. Keystone is this fixture's only database consumer, and the
// webhook materializes spec.infrastructure.database whenever it is omitted (3
// Galera replicas, 100Gi) — so provisioning the declared set rather than the
// resolved one would leave a full Galera cluster nothing talks to, with
// InfrastructureReady blocked on it coming up.
func TestReconcileInfrastructure_SkipsSharedInstancesNoServiceResolvesTo(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := dedicatedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	var mariadbList mariadbv1alpha1.MariaDBList
	g.Expect(c.List(context.Background(), &mariadbList)).To(Succeed())
	g.Expect(mariadbList.Items).To(HaveLen(1))
	g.Expect(mariadbList.Items[0].Name).To(Equal("cp-keystone-db"),
		"the shared MariaDB has no consumer left and must not be provisioned")

	memcachedList := &unstructured.UnstructuredList{}
	memcachedList.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.List(context.Background(), memcachedList)).To(Succeed())
	var names []string
	for _, item := range memcachedList.Items {
		names = append(names, item.GetName())
	}
	g.Expect(names).To(ConsistOf("cp-keystone-cache", "cp-horizon-cache"),
		"the shared Memcached has no consumer left and must not be provisioned")
}

// TestReconcileInfrastructure_PartialOptOutKeepsConsumedSharedCache is the other
// half of the rule: a shared instance a service STILL resolves to is provisioned
// as before. Keystone here takes only a dedicated database, so the shared cache
// keeps its consumer while the shared database loses its only one.
func TestReconcileInfrastructure_PartialOptOutKeepsConsumedSharedCache(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := dedicatedInfraControlPlane()
	// Drop both dedicated caches: every service is back on the shared cache, and
	// only the database is dedicated.
	cp.Spec.Services.Keystone.DedicatedBackingServices.Cache = nil
	cp.Spec.Services.Horizon = nil

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	var mariadbList mariadbv1alpha1.MariaDBList
	g.Expect(c.List(context.Background(), &mariadbList)).To(Succeed())
	g.Expect(mariadbList.Items).To(HaveLen(1))
	g.Expect(mariadbList.Items[0].Name).To(Equal("cp-keystone-db"))

	memcachedList := &unstructured.UnstructuredList{}
	memcachedList.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.List(context.Background(), memcachedList)).To(Succeed())
	g.Expect(memcachedList.Items).To(HaveLen(1))
	g.Expect(memcachedList.Items[0].GetName()).To(Equal("openstack-memcached"),
		"the shared cache still has a consumer and must still be provisioned")
}

// TestManagedInfraInstances_DeduplicatesOnChildIdentity covers the
// webhook-bypassed collision the admission rule (validateDedicatedBackingServices
// rejects a duplicate clusterRef name) makes unreachable on the API path. Two
// entries resolving to ONE child CR would run ensure against it twice per pass,
// each projecting a different topology; because the controller Owns() the child
// with no update predicate, each of those writes re-enqueues the ControlPlane —
// a self-sustaining loop of conflicting writes. Deduplicating on (kind, name)
// fails closed: one entry, one projection.
func TestManagedInfraInstances_DeduplicatesOnChildIdentity(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := dedicatedInfraControlPlane()
	// Direct-to-etcd shape: Keystone's dedicated cache collides with the shared
	// one Horizon still resolves to.
	cp.Spec.Services.Keystone.DedicatedBackingServices.Cache.ClusterRef.Name = "openstack-memcached"
	cp.Spec.Services.Horizon.DedicatedBackingServices = nil

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	var caches int
	for _, inst := range instances {
		if inst.kind == "Memcached" {
			caches++
		}
	}
	g.Expect(caches).To(Equal(1), "the colliding declarations must resolve to ONE managed instance")

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-memcached", Namespace: childNamespace(cp),
	}, u)).To(Succeed())
	replicas, found, nerr := unstructured.NestedInt64(u.Object, "spec", "replicas")
	g.Expect(nerr).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())
	g.Expect(replicas).To(Equal(int64(1)),
		"the first resolution wins outright; the second must not re-project a conflicting topology")
}

// TestReconcileInfrastructure_DedicatedNotReadyGatesCollectively verifies
// readiness is gated across the WHOLE managed set: with every other instance
// Ready but one dedicated instance still converging, InfrastructureReady stays
// False and the message names the pending instance — so the consuming service's
// projection (gated on InfrastructureReady) is deferred until the database it
// actually talks to is up.
func TestReconcileInfrastructure_DedicatedNotReadyGatesCollectively(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := dedicatedInfraControlPlane()

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(
		cp,
		readyMemcached("cp-keystone-cache", childNamespace(cp)),
		readyMemcached("cp-horizon-cache", childNamespace(cp)),
	).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	// The dedicated MariaDB is freshly created by this pass and carries no Ready
	// condition yet — the only instance still converging.
	res, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse),
		"a pending DEDICATED instance must hold InfrastructureReady False even when every other instance is Ready")
	g.Expect(cond.Reason).To(Equal("WaitingForDatabase"))
	g.Expect(cond.Message).To(ContainSubstring("cp-keystone-db"),
		"the message must name the pending instance")
	g.Expect(cond.Message).To(ContainSubstring("dedicatedBackingServices.database"),
		"the message must name where the pending instance was declared")
}

// TestReconcileInfrastructure_DedicatedAdoptsExistingWithoutMutating verifies the
// adoption-safe path applies to a dedicated instance exactly as it does to a
// shared one: a pre-existing, externally-provisioned CR under the dedicated name
// is adopted read-only — never reshaped, never GC-claimed — so pointing a service
// at an operator-managed-elsewhere instance cannot destroy it.
func TestReconcileInfrastructure_DedicatedAdoptsExistingWithoutMutating(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := dedicatedInfraControlPlane()

	existingSize := resource.MustParse("50Gi")
	existing := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-keystone-db", Namespace: childNamespace(cp)},
		Spec: mariadbv1alpha1.MariaDBSpec{
			Replicas: 3,
			Storage: mariadbv1alpha1.Storage{
				Size:             &existingSize,
				StorageClassName: "premium",
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, existing).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred(), "adopting a pre-existing dedicated instance must not error")

	var mariadb mariadbv1alpha1.MariaDB
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "cp-keystone-db", Namespace: childNamespace(cp),
	}, &mariadb)).To(Succeed())
	g.Expect(mariadb.Spec.Replicas).To(Equal(int32(3)),
		"an adopted dedicated MariaDB must not be reshaped to the declared topology")
	g.Expect(mariadb.Spec.Storage.StorageClassName).To(Equal("premium"))
	g.Expect(mariadb.OwnerReferences).To(BeEmpty(),
		"must not claim GC ownership of a pre-existing dedicated instance")
}

// TestReconcileInfrastructure_DedicatedBrownfieldProvisionsNothing covers the
// managed-versus-brownfield split at the dedicated level: a dedicated instance
// that references an externally operated endpoint provisions no child CR. Keystone
// is this fixture's only database consumer and it points at an external one, so no
// MariaDB is created at all — the shared managed database it opted out of has no
// consumer left. The shared cache still has one (Horizon resolves to it), so it is
// still provisioned.
func TestReconcileInfrastructure_DedicatedBrownfieldProvisionsNothing(t *testing.T) {
	g := NewGomegaWithT(t)

	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			DedicatedBackingServices: &c5c3v1alpha1.KeystoneDedicatedBackingServicesSpec{
				Database: &commonv1.DatabaseSpec{
					Host:      "keystone-db.example.com",
					Port:      3306,
					Database:  "keystone",
					SecretRef: commonv1.SecretRefSpec{Name: "keystone-db"},
				},
				Cache: &commonv1.CacheSpec{
					Servers: []string{"keystone-mc.example.com:11211"},
					Backend: commonv1.DefaultCacheBackend,
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	var mariadbList mariadbv1alpha1.MariaDBList
	g.Expect(c.List(context.Background(), &mariadbList)).To(Succeed())
	g.Expect(mariadbList.Items).To(BeEmpty(),
		"a brownfield dedicated database provisions nothing, and the shared managed database "+
			"Keystone opted out of has no consumer left")

	// Horizon is NOT declared here, so it resolves to no cache at all — the shared
	// managed cache Keystone opted out of therefore has no consumer and is not
	// provisioned. (Enumerating the shared cache for an undeclared Horizon would
	// provision an instance nothing talks to, and — once services can be placed in
	// separate namespaces — hold InfrastructureReady behind a cache for a service
	// that does not exist; see the Horizon gate in managedInfraInstances.)
	memcachedList := &unstructured.UnstructuredList{}
	memcachedList.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.List(context.Background(), memcachedList)).To(Succeed())
	g.Expect(memcachedList.Items).To(BeEmpty(),
		"a brownfield dedicated cache provisions nothing, and no declared service resolves to the shared cache")
}

// --- per-service namespaces (issue #646): backing services follow the service ---

// splitNamespaceControlPlane places Keystone and Horizon in namespaces of their
// own, both on the SHARED spec.infrastructure block. Each namespace must
// therefore get its own set of instances materialized from that one declaration.
func splitNamespaceControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := managedInfraControlPlane()
	cp.Namespace = "openstack"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{
				Name:      "identity",
				Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			},
		},
		Horizon: &c5c3v1alpha1.ServiceHorizonSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{
				Name:      "dashboard",
				Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			},
		},
	}
	return cp
}

// TestManagedInfraInstances_FollowTheServiceNamespace pins the core of "backing
// services follow the namespace": the SAME shared spec.infrastructure block
// materializes one instance per namespace that consumes it. Keystone and Horizon
// placed apart yield a database and a cache in the identity namespace and a
// second cache in the dashboard namespace — not one set in the ControlPlane's.
func TestManagedInfraInstances_FollowTheServiceNamespace(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := splitNamespaceControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})

	type placement struct{ kind, name, namespace string }
	got := make([]placement, 0, len(instances))
	for _, inst := range instances {
		got = append(got, placement{inst.kind, inst.name, inst.namespace})
	}
	g.Expect(got).To(ConsistOf(
		placement{"MariaDB", "openstack-db", "identity"},
		placement{"Memcached", "openstack-memcached", "identity"},
		placement{"Memcached", "openstack-memcached", "dashboard"},
	), "each namespace hosting a service gets its own instances from the shared block")
}

// TestManagedInfraInstances_ColocatedServicesShare verifies the dedup: services
// placed in the SAME namespace share that namespace's instances, so the shared
// cache is ensured once, not twice.
func TestManagedInfraInstances_ColocatedServicesShare(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := splitNamespaceControlPlane()
	cp.Spec.Services.Horizon.Namespace.Name = "identity"
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	g.Expect(instances).To(HaveLen(2), "co-located services share one database and one cache")
	for _, inst := range instances {
		g.Expect(inst.namespace).To(Equal("identity"))
	}
}

// TestManagedInfraInstances_UnassignedIsUnchanged pins the default: a ControlPlane
// with no namespace assignments enumerates exactly what it always did — one
// database and one cache, both in the ControlPlane's own namespace.
func TestManagedInfraInstances_UnassignedIsUnchanged(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Horizon:  &c5c3v1alpha1.ServiceHorizonSpec{},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	g.Expect(instances).To(HaveLen(2))
	for _, inst := range instances {
		g.Expect(inst.namespace).To(Equal(cp.Namespace))
	}
}

// TestReconcileInfrastructure_CrossNamespaceChildrenAreLabelledNotOwned verifies
// the ownership substitute: a backing service in a service namespace carries the
// ownership labels and NO owner reference (Kubernetes forbids a cross-namespace
// one), while one in the ControlPlane's own namespace keeps its owner reference.
func TestReconcileInfrastructure_CrossNamespaceChildrenAreLabelledNotOwned(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := splitNamespaceControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	var mariadb mariadbv1alpha1.MariaDB
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-db", Namespace: "identity",
	}, &mariadb)).To(Succeed(), "the database must be provisioned in Keystone's namespace")
	g.Expect(mariadb.OwnerReferences).To(BeEmpty(),
		"a cross-namespace child cannot carry an owner reference")
	g.Expect(mariadb.Labels).To(HaveKeyWithValue(controlPlaneNameLabel, "cp"))
	g.Expect(mariadb.Labels).To(HaveKeyWithValue(controlPlaneNamespaceLabel, "openstack"))

	// Nothing lands in the ControlPlane's own namespace: no service resolves there.
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-db", Namespace: "openstack",
	}, &mariadbv1alpha1.MariaDB{})).NotTo(Succeed())
}

// TestEnsureMariaDB_RefusesToReshapeAForeignInstance verifies the never-adopt
// guard survives the cross-namespace move: a MariaDB in a service namespace that
// carries neither our owner reference nor our labels is adopted read-only — its
// topology is never re-projected, and it is never claimed.
func TestEnsureMariaDB_RefusesToReshapeAForeignInstance(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := splitNamespaceControlPlane()

	foreign := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: "identity"},
		Spec:       mariadbv1alpha1.MariaDBSpec{Replicas: 1},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, foreign).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, "identity")
	g.Expect(err).NotTo(HaveOccurred())

	var live mariadbv1alpha1.MariaDB
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-db", Namespace: "identity",
	}, &live)).To(Succeed())
	g.Expect(live.Spec.Replicas).To(Equal(int32(1)),
		"an externally-provisioned instance must not have its topology re-projected")
	g.Expect(live.Spec.PodSecurityContext).To(BeNil(),
		"an externally-provisioned instance must not gain a pod security context")
	g.Expect(live.Spec.SecurityContext).To(BeNil(),
		"an externally-provisioned instance must not gain a container security context")
	g.Expect(live.Labels).NotTo(HaveKey(controlPlaneNameLabel),
		"ownership must never be claimed over an instance we did not create")
}

// seedMemcached builds the Memcached openstack-memcached in namespace with no
// owner reference. labels and spec.replicas are set only when non-nil, so a test
// can seed an unlabelled instance or one whose replica count is absent.
func seedMemcached(namespace string, labels map[string]string, replicas *int64) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cache.MemcachedGVK)
	u.SetName("openstack-memcached")
	u.SetNamespace(namespace)
	if replicas != nil {
		_ = unstructured.SetNestedField(u.Object, *replicas, "spec", "replicas")
	}
	if labels != nil {
		u.SetLabels(labels)
	}
	return u
}

// getMemcached reads openstack-memcached in namespace through c and returns it
// with its spec.replicas and whether that field is set. The Get has to succeed:
// no Memcached pass ever deletes the instance it compares.
func getMemcached(g Gomega, c client.Client, namespace string) (*unstructured.Unstructured, int64, bool) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(c.Get(context.Background(), types.NamespacedName{
		Name: "openstack-memcached", Namespace: namespace,
	}, u)).To(Succeed(), "the Memcached in %q must still exist", namespace)
	replicas, found, err := unstructured.NestedInt64(u.Object, "spec", "replicas")
	g.Expect(err).NotTo(HaveOccurred())
	return u, replicas, found
}

// memcachedUpdateInterceptor counts every Memcached Update in *updates and fails
// it with err when err is non-nil. Every other Update, and a Memcached one when
// err is nil, reaches the wrapped client, so a test can pin how many writes a
// pass issued at the API seam and what a rejected one returns.
func memcachedUpdateInterceptor(updates *int, err error) interceptor.Funcs {
	return interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object,
			opts ...client.UpdateOption,
		) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == "Memcached" {
				*updates++
				if err != nil {
					return err
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	}
}

// TestEnsureMemcached_CrossNamespaceOwnedReconcilesReplicas verifies a cache in a
// service namespace, owned through the ownership labels because no owner
// reference is possible there, has spec.replicas re-projected like an
// owner-referenced one: up, down, and from an absent field. The object keeps its
// labels, gains no owner reference, and a scale-down never deletes it.
func TestEnsureMemcached_CrossNamespaceOwnedReconcilesReplicas(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas *int64
	}{
		{name: "scale up", replicas: ptr.To(int64(1))},
		{name: "scale down", replicas: ptr.To(int64(5))},
		{name: "spec.replicas absent", replicas: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			s := infraTestScheme(t)
			cp := splitNamespaceControlPlane() // Cache.Replicas = 3

			seed := seedMemcached("identity", controlPlaneChildLabels(cp), tc.replicas)
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			_, err := r.ensureMemcached(ctx, c, cp, &cp.Spec.Infrastructure.Cache, nil, "identity")
			g.Expect(err).NotTo(HaveOccurred())

			live, replicas, found := getMemcached(g, c, "identity")
			g.Expect(found).To(BeTrue())
			g.Expect(replicas).To(Equal(int64(3)),
				"a label-owned Memcached must have spec.replicas reconciled to the declared cache.replicas")
			g.Expect(live.GetOwnerReferences()).To(BeEmpty(),
				"a cross-namespace child cannot carry an owner reference")
			g.Expect(live.GetLabels()).To(HaveKeyWithValue(controlPlaneNameLabel, "cp"))
			g.Expect(live.GetLabels()).To(HaveKeyWithValue(controlPlaneNamespaceLabel, "openstack"))
		})
	}
}

// TestEnsureMemcached_OwnedAtDeclaredCountWritesNothing pins the steady state: a
// label-owned cache already at the declared count, resources, security and
// availability is compared, not rewritten.
func TestEnsureMemcached_OwnedAtDeclaredCountWritesNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := splitNamespaceControlPlane()

	updates := 0
	seed := seedMemcached("identity", controlPlaneChildLabels(cp), ptr.To(int64(3)))
	g.Expect(unstructured.SetNestedMap(seed.Object, wantMemcachedSecurity(), "spec", "security")).To(Succeed())
	g.Expect(unstructured.SetNestedMap(seed.Object, wantMemcachedHA("soft", 1), "spec", "highAvailability")).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).
		WithInterceptorFuncs(memcachedUpdateInterceptor(&updates, nil)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, "identity")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(updates).To(BeZero(), "a cache at the declared count, resources and security must not be written")
}

// TestEnsureMemcached_RefusesToReshapeAForeignInstance verifies the never-adopt
// guard holds for a cache in a service namespace: an instance without our owner
// reference whose labels do not name this ControlPlane, exactly and in full, is
// adopted read-only. Its replica count and its labels stay as seeded.
func TestEnsureMemcached_RefusesToReshapeAForeignInstance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
	}{
		{name: "no labels", labels: nil},
		{
			name:   "labels naming another ControlPlane",
			labels: map[string]string{controlPlaneNameLabel: "other", controlPlaneNamespaceLabel: "openstack"},
		},
		{
			name:   "labels naming cp in another namespace",
			labels: map[string]string{controlPlaneNameLabel: "cp", controlPlaneNamespaceLabel: "elsewhere"},
		},
		{
			name:   "the name label alone",
			labels: map[string]string{controlPlaneNameLabel: "cp"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			s := infraTestScheme(t)
			cp := splitNamespaceControlPlane()

			seed := seedMemcached("identity", tc.labels, ptr.To(int64(1)))
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			_, err := r.ensureMemcached(ctx, c, cp, &cp.Spec.Infrastructure.Cache, nil, "identity")
			g.Expect(err).NotTo(HaveOccurred())

			live, replicas, _ := getMemcached(g, c, "identity")
			g.Expect(replicas).To(Equal(int64(1)),
				"an externally-provisioned cache must not have its replica count re-projected")
			g.Expect(live.GetOwnerReferences()).To(BeEmpty(),
				"ownership must never be claimed over an instance we did not create")
			g.Expect(live.GetLabels()).To(Equal(tc.labels), "an adopted cache must keep its labels as seeded")
			_, found, nerr := unstructured.NestedFieldNoCopy(live.Object, "spec", "security")
			g.Expect(nerr).NotTo(HaveOccurred())
			g.Expect(found).To(BeFalse(), "an adopted cache must not gain spec.security")
		})
	}
}

// TestEnsureMemcached_LabelOwnedInOwnNamespaceReconcilesReplicas pins that the
// ownership labels make a cache ours in the ControlPlane's own namespace too,
// the way isControlPlaneChild answers for ensureMariaDB there. A cache that
// carries them but no owner reference is re-projected, not adopted read-only;
// scaling it drops cached entries and no data, unlike the bus, which gates on the
// owner reference alone.
func TestEnsureMemcached_LabelOwnedInOwnNamespaceReconcilesReplicas(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := splitNamespaceControlPlane() // Cache.Replicas = 3

	seed := seedMemcached(cp.Namespace, controlPlaneChildLabels(cp), ptr.To(int64(1)))
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, cp.Namespace)
	g.Expect(err).NotTo(HaveOccurred())

	_, replicas, found := getMemcached(g, c, cp.Namespace)
	g.Expect(found).To(BeTrue())
	g.Expect(replicas).To(Equal(int64(3)),
		"a label-owned cache in the ControlPlane's own namespace must have spec.replicas reconciled")
}

// TestEnsureMemcached_OwnedWriteErrorsAreWrapped pins the failures of the
// owned re-projection on a label-owned cache: a rejected Update, a
// spec.replicas that is not an integer, and a spec.security that is not a map.
// Each is returned wrapped, naming the cache, and reports not ready. A
// malformed field is refused before any write.
func TestEnsureMemcached_OwnedWriteErrorsAreWrapped(t *testing.T) {
	sentinel := errors.New("update rejected")

	t.Run("update", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := splitNamespaceControlPlane()

		updates := 0
		seed := seedMemcached("identity", controlPlaneChildLabels(cp), ptr.To(int64(1)))
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).
			WithInterceptorFuncs(memcachedUpdateInterceptor(&updates, sentinel)).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		ready, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, "identity")
		g.Expect(ready).To(BeFalse())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(HavePrefix(`updating owned Memcached "openstack-memcached": `))
		g.Expect(errors.Is(err, sentinel)).To(BeTrue(), "the Update error must stay unwrappable")
		g.Expect(updates).To(Equal(1))
	})

	t.Run("malformed", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := splitNamespaceControlPlane()

		updates := 0
		seed := seedMemcached("identity", controlPlaneChildLabels(cp), nil)
		g.Expect(unstructured.SetNestedField(seed.Object, "three", "spec", "replicas")).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).
			WithInterceptorFuncs(memcachedUpdateInterceptor(&updates, nil)).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		ready, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, "identity")
		g.Expect(ready).To(BeFalse())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(HavePrefix(`reading Memcached "openstack-memcached" spec.replicas: `))
		g.Expect(updates).To(BeZero(), "a count that cannot be read must not be overwritten")
	})

	t.Run("malformed security", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := splitNamespaceControlPlane()

		updates := 0
		seed := seedMemcached("identity", controlPlaneChildLabels(cp), ptr.To(int64(3)))
		g.Expect(unstructured.SetNestedField(seed.Object, "x", "spec", "security")).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).
			WithInterceptorFuncs(memcachedUpdateInterceptor(&updates, nil)).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		ready, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, "identity")
		g.Expect(ready).To(BeFalse())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(HavePrefix(`reading Memcached "openstack-memcached" spec.security: `))
		g.Expect(updates).To(BeZero(), "a spec.security that cannot be read must not be overwritten")
	})
}

// TestReconcileInfrastructure_CrossNamespaceCacheUpdateErrorSurfacesMemcachedError
// verifies a failed re-projection of a label-owned cache reaches the ControlPlane:
// the pass returns the error for backoff and InfrastructureReady turns False with
// reason MemcachedError, naming the cache, its namespace, and where it is
// declared. The Keystone database in the same namespace is created first, through
// a Create the interceptor does not touch.
func TestReconcileInfrastructure_CrossNamespaceCacheUpdateErrorSurfacesMemcachedError(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := splitNamespaceControlPlane()
	sentinel := errors.New("update rejected")

	updates := 0
	seed := seedMemcached("identity", controlPlaneChildLabels(cp), ptr.To(int64(1)))
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).
		WithInterceptorFuncs(memcachedUpdateInterceptor(&updates, sentinel)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	res, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(errors.Is(err, sentinel)).To(BeTrue(), "the Update error must reach the caller for backoff")
	g.Expect(res).To(Equal(ctrl.Result{}))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("MemcachedError"))
	g.Expect(cond.Message).To(HavePrefix(
		`ensuring Memcached "openstack-memcached" in namespace "identity" (spec.infrastructure.cache): ` +
			`updating owned Memcached`,
	))
}

// TestManagedInfraInstances_UndeclaredHorizonHasNoCache pins the Horizon gate: a
// ControlPlane that declares only Keystone must not enumerate a cache for a
// dashboard that does not exist. While every service shared the ControlPlane's
// namespace an undeclared Horizon's shared cache simply deduplicated against
// Keystone's; once Keystone is placed in a namespace of its own the phantom
// dashboard cache would be a distinct instance in the ControlPlane's namespace,
// with no consumer, holding InfrastructureReady back forever.
func TestManagedInfraInstances_UndeclaredHorizonHasNoCache(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Namespace = "openstack"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "identity"},
		},
		// Horizon deliberately unset.
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})

	type placement struct{ kind, namespace string }
	got := make([]placement, 0, len(instances))
	for _, inst := range instances {
		got = append(got, placement{inst.kind, inst.namespace})
	}
	g.Expect(got).To(ConsistOf(
		placement{"MariaDB", "identity"},
		placement{"Memcached", "identity"},
	), "only Keystone's own database and cache are provisioned; no phantom dashboard cache")
}

// --- Glance (issue #672): a third database + cache consumer ---

// TestManagedInfraInstances_GlanceEnumeratedOnlyWhenDeclared pins the
// no-consumer-no-instance rule for Glance: an undeclared Glance enumerates
// nothing, and a co-located declared Glance resolves to the SAME shared database
// and cache as Keystone, so the entries dedup away rather than provisioning a
// second set.
func TestManagedInfraInstances_GlanceEnumeratedOnlyWhenDeclared(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	// Without services.glance: only Keystone's shared database and cache.
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2))

	// With services.glance sharing the ControlPlane's namespace: Glance resolves to
	// the same shared instances, so the (kind, namespace, name) dedup collapses
	// them — still two.
	cp.Spec.Services.Glance = &c5c3v1alpha1.ServiceGlanceSpec{}
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2),
		"a co-located Glance shares Keystone's instances, so nothing new is enumerated")
}

// TestManagedInfraInstances_GlanceDedicatedNamespaceMaterializesInstances verifies
// backing services follow Glance into a namespace of its own: the shared block
// materializes a second database and cache in the Glance namespace, distinct from
// Keystone's in the ControlPlane's namespace.
func TestManagedInfraInstances_GlanceDedicatedNamespaceMaterializesInstances(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Namespace = "openstack"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Glance: &c5c3v1alpha1.ServiceGlanceSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "images"},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	type placement struct{ kind, name, namespace string }
	got := make([]placement, 0, len(instances))
	for _, inst := range instances {
		got = append(got, placement{inst.kind, inst.name, inst.namespace})
	}
	g.Expect(got).To(ConsistOf(
		placement{"MariaDB", "openstack-db", "openstack"},
		placement{"Memcached", "openstack-memcached", "openstack"},
		placement{"MariaDB", "openstack-db", "images"},
		placement{"Memcached", "openstack-memcached", "images"},
	), "Glance placed apart materializes the shared block a second time in its namespace")
}

// TestManagedInfraInstances_GlanceDedicatedBackingServices verifies a Glance that
// opts into a dedicated database is enumerated as its own instance (declared at
// the dedicated path), while its still-shared cache dedups against Keystone's.
func TestManagedInfraInstances_GlanceDedicatedBackingServices(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Glance: &c5c3v1alpha1.ServiceGlanceSpec{
			DedicatedBackingServices: &c5c3v1alpha1.GlanceDedicatedBackingServicesSpec{
				Database: &commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "cp-glance-db"},
					Database:   "glance",
					SecretRef:  commonv1.SecretRefSpec{Name: "glance-db"},
					Replicas:   1,
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	byName := make(map[string]infraInstance, len(instances))
	for _, inst := range instances {
		byName[inst.kind+"/"+inst.name] = inst
	}
	g.Expect(byName).To(HaveKey("MariaDB/cp-glance-db"))
	g.Expect(byName["MariaDB/cp-glance-db"].declaredAt).To(
		Equal("spec.services.glance.dedicatedBackingServices.database"),
	)
	// Keystone still shares the ControlPlane database, and Glance's own cache is
	// not dedicated — so it resolves to (and dedups against) the shared cache
	// Keystone consumes.
	g.Expect(byName).To(HaveKey("MariaDB/openstack-db"))
	g.Expect(byName).To(HaveKey("Memcached/openstack-memcached"))
}

// --- Placement: a fourth database + cache consumer ---

// TestManagedInfraInstances_PlacementEnumeratedOnlyWhenDeclared pins the
// no-consumer-no-instance rule for Placement: an undeclared Placement enumerates
// nothing, and a co-located declared Placement resolves to the SAME shared
// database and cache as Keystone, so the entries dedup away rather than
// provisioning a second set.
func TestManagedInfraInstances_PlacementEnumeratedOnlyWhenDeclared(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	// Without services.placement: only Keystone's shared database and cache.
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2))

	// With services.placement sharing the ControlPlane's namespace: Placement
	// resolves to the same shared instances, so the (kind, namespace, name) dedup
	// collapses them — still two.
	cp.Spec.Services.Placement = &c5c3v1alpha1.ServicePlacementSpec{}
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2),
		"a co-located Placement shares Keystone's instances, so nothing new is enumerated")
}

// TestManagedInfraInstances_PlacementDedicatedNamespaceMaterializesInstances
// verifies backing services follow Placement into a namespace of its own: the
// shared block materializes a second database and cache in the Placement
// namespace, distinct from Keystone's in the ControlPlane's namespace.
func TestManagedInfraInstances_PlacementDedicatedNamespaceMaterializesInstances(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Namespace = "openstack"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Placement: &c5c3v1alpha1.ServicePlacementSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "compute"},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	type instancePlacement struct{ kind, name, namespace string }
	got := make([]instancePlacement, 0, len(instances))
	for _, inst := range instances {
		got = append(got, instancePlacement{inst.kind, inst.name, inst.namespace})
	}
	g.Expect(got).To(ConsistOf(
		instancePlacement{"MariaDB", "openstack-db", "openstack"},
		instancePlacement{"Memcached", "openstack-memcached", "openstack"},
		instancePlacement{"MariaDB", "openstack-db", "compute"},
		instancePlacement{"Memcached", "openstack-memcached", "compute"},
	), "Placement placed apart materializes the shared block a second time in its namespace")
}

// TestManagedInfraInstances_PlacementDedicatedBackingServices verifies a Placement
// that opts into a dedicated database is enumerated as its own instance (declared
// at the dedicated path), while its still-shared cache dedups against Keystone's.
func TestManagedInfraInstances_PlacementDedicatedBackingServices(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Placement: &c5c3v1alpha1.ServicePlacementSpec{
			DedicatedBackingServices: &c5c3v1alpha1.PlacementDedicatedBackingServicesSpec{
				Database: &commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "cp-placement-db"},
					Database:   "placement",
					SecretRef:  commonv1.SecretRefSpec{Name: "placement-db"},
					Replicas:   1,
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	byName := make(map[string]infraInstance, len(instances))
	for _, inst := range instances {
		byName[inst.kind+"/"+inst.name] = inst
	}
	g.Expect(byName).To(HaveKey("MariaDB/cp-placement-db"))
	g.Expect(byName["MariaDB/cp-placement-db"].declaredAt).To(
		Equal("spec.services.placement.dedicatedBackingServices.database"),
	)
	// Keystone still shares the ControlPlane database, and Placement's own cache is
	// not dedicated — so it resolves to (and dedups against) the shared cache
	// Keystone consumes.
	g.Expect(byName).To(HaveKey("MariaDB/openstack-db"))
	g.Expect(byName).To(HaveKey("Memcached/openstack-memcached"))
}

// --- Barbican: a fifth database + cache consumer ---

// TestManagedInfraInstances_BarbicanEnumeratedOnlyWhenDeclared pins the
// no-consumer-no-instance rule for Barbican: an undeclared Barbican enumerates
// nothing, and a co-located declared Barbican resolves to the SAME shared database
// and cache as Keystone, so the entries dedup away rather than provisioning a
// second set.
func TestManagedInfraInstances_BarbicanEnumeratedOnlyWhenDeclared(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	// Without services.barbican: only Keystone's shared database and cache.
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2))

	// With services.barbican sharing the ControlPlane's namespace: Barbican
	// resolves to the same shared instances, so the (kind, namespace, name) dedup
	// collapses them, still two.
	cp.Spec.Services.Barbican = &c5c3v1alpha1.ServiceBarbicanSpec{
		SecretStore: c5c3v1alpha1.ServiceBarbicanSecretStoreSpec{
			Dedicated: &c5c3v1alpha1.BarbicanDedicatedSecretStoreSpec{},
		},
	}
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2),
		"a co-located Barbican shares Keystone's instances, so nothing new is enumerated")
}

// TestManagedInfraInstances_BarbicanDedicatedBackingServices verifies a Barbican
// that opts into a dedicated database and a dedicated cache is enumerated as its
// own pair of instances, each declared at the dedicated path and placed in the
// namespace the Barbican service occupies. The dedicated database carries
// credentialsMode Static, the only mode the webhook admits for one: the OpenBao
// database engine is bootstrapped per namespace against the SHARED cluster, so no
// engine role could issue credentials for it.
func TestManagedInfraInstances_BarbicanDedicatedBackingServices(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Namespace = "openstack"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Barbican: &c5c3v1alpha1.ServiceBarbicanSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "key-manager"},
			SecretStore: c5c3v1alpha1.ServiceBarbicanSecretStoreSpec{
				Dedicated: &c5c3v1alpha1.BarbicanDedicatedSecretStoreSpec{},
			},
			DedicatedBackingServices: &c5c3v1alpha1.BarbicanDedicatedBackingServicesSpec{
				Database: &commonv1.DatabaseSpec{
					ClusterRef:      &corev1.LocalObjectReference{Name: "cp-barbican-db"},
					Database:        "barbican",
					SecretRef:       commonv1.SecretRefSpec{Name: "barbican-db"},
					CredentialsMode: commonv1.CredentialsModeStatic,
					Replicas:        1,
				},
				Cache: &commonv1.CacheSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "cp-barbican-memcached"},
					Backend:    "dogpile.cache.pymemcache",
					Replicas:   1,
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	byName := make(map[string]infraInstance, len(instances))
	for _, inst := range instances {
		byName[inst.kind+"/"+inst.name] = inst
	}
	g.Expect(byName).To(HaveKey("MariaDB/cp-barbican-db"))
	g.Expect(byName["MariaDB/cp-barbican-db"].declaredAt).To(
		Equal("spec.services.barbican.dedicatedBackingServices.database"),
	)
	g.Expect(byName["MariaDB/cp-barbican-db"].namespace).To(Equal("key-manager"),
		"the backing services follow the service into its namespace")
	g.Expect(byName).To(HaveKey("Memcached/cp-barbican-memcached"))
	g.Expect(byName["Memcached/cp-barbican-memcached"].declaredAt).To(
		Equal("spec.services.barbican.dedicatedBackingServices.cache"),
	)
	g.Expect(byName["Memcached/cp-barbican-memcached"].namespace).To(Equal("key-manager"))
	// Keystone still shares the ControlPlane's own instances.
	g.Expect(byName).To(HaveKey("MariaDB/openstack-db"))
	g.Expect(byName).To(HaveKey("Memcached/openstack-memcached"))
}

// TestBarbicanDeclaredAt_FallsBackToTheSharedBlock is the other half of the
// declaredAt contract: a Barbican that declares no dedicated instance resolves to
// the shared block, and the condition message names spec.infrastructure rather
// than a per-service path nobody wrote.
func TestBarbicanDeclaredAt_FallsBackToTheSharedBlock(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := managedInfraControlPlane()
	cp.Spec.Services.Barbican = &c5c3v1alpha1.ServiceBarbicanSpec{
		SecretStore: c5c3v1alpha1.ServiceBarbicanSecretStoreSpec{
			Dedicated: &c5c3v1alpha1.BarbicanDedicatedSecretStoreSpec{},
		},
	}

	g.Expect(barbicanDatabaseDeclaredAt(cp)).To(Equal("spec.infrastructure.database"))
	g.Expect(barbicanCacheDeclaredAt(cp)).To(Equal("spec.infrastructure.cache"))
}

// --- Neutron: a sixth database + cache consumer ---

// TestManagedInfraInstances_NeutronEnumeratedOnlyWhenDeclared pins the
// no-consumer-no-instance rule for Neutron: an undeclared Neutron enumerates
// nothing, and a co-located declared Neutron resolves to the SAME shared database
// and cache as Keystone, so the entries dedup away rather than provisioning a
// second set.
func TestManagedInfraInstances_NeutronEnumeratedOnlyWhenDeclared(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	// Without services.neutron: only Keystone's shared database and cache.
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2))

	// With services.neutron sharing the ControlPlane's namespace: Neutron resolves
	// to the same shared instances, so the (kind, namespace, name) dedup collapses
	// them, still two.
	cp.Spec.Services.Neutron = &c5c3v1alpha1.ServiceNeutronSpec{
		OVN: c5c3v1alpha1.NeutronOVNSpec{
			CentralRef: c5c3v1alpha1.NeutronOVNCentralRef{Name: "ovn"},
		},
	}
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2),
		"a co-located Neutron shares Keystone's instances, so nothing new is enumerated")
}

// TestManagedInfraInstances_NeutronDedicatedBackingServices verifies a Neutron
// that opts into a dedicated database is enumerated as its own instance (declared
// at the dedicated path) in the namespace the network service occupies, while its
// still-shared cache dedups against Keystone's and keeps naming the shared block.
func TestManagedInfraInstances_NeutronDedicatedBackingServices(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Namespace = "openstack"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Neutron: &c5c3v1alpha1.ServiceNeutronSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "network"},
			OVN: c5c3v1alpha1.NeutronOVNSpec{
				CentralRef: c5c3v1alpha1.NeutronOVNCentralRef{Name: "ovn"},
			},
			DedicatedBackingServices: &c5c3v1alpha1.NeutronDedicatedBackingServicesSpec{
				Database: &commonv1.DatabaseSpec{
					ClusterRef:      &corev1.LocalObjectReference{Name: "cp-neutron-db"},
					Database:        "neutron",
					SecretRef:       commonv1.SecretRefSpec{Name: "neutron-db"},
					CredentialsMode: commonv1.CredentialsModeStatic,
					Replicas:        1,
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	byName := make(map[string]infraInstance, len(instances))
	for _, inst := range instances {
		byName[inst.kind+"/"+inst.name] = inst
	}
	g.Expect(byName).To(HaveKey("MariaDB/cp-neutron-db"))
	g.Expect(byName["MariaDB/cp-neutron-db"].declaredAt).To(
		Equal("spec.services.neutron.dedicatedBackingServices.database"),
	)
	g.Expect(byName["MariaDB/cp-neutron-db"].namespace).To(Equal("network"),
		"the backing services follow the service into its namespace")
	// Keystone still shares the ControlPlane database, and Neutron's own cache is
	// not dedicated, so it resolves to the shared cache materialized a second time
	// in the network namespace.
	g.Expect(byName).To(HaveKey("MariaDB/openstack-db"))
	g.Expect(byName).To(HaveKey("Memcached/openstack-memcached"))
	g.Expect(neutronCacheDeclaredAt(cp)).To(Equal("spec.infrastructure.cache"),
		"an undeclared dedicated cache keeps naming the shared block")
}

// --- Cinder: a seventh database + cache consumer ---

// TestManagedInfraInstances_CinderEnumeratedOnlyWhenDeclared pins the
// no-consumer-no-instance rule for Cinder: an undeclared Cinder enumerates
// nothing, and a co-located declared Cinder resolves to the SAME shared database
// and cache as Keystone, so the entries dedup away rather than provisioning a
// second set.
func TestManagedInfraInstances_CinderEnumeratedOnlyWhenDeclared(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	// Without services.cinder: only Keystone's shared database and cache.
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2))

	// With services.cinder sharing the ControlPlane's namespace: Cinder resolves
	// to the same shared instances, so the (kind, namespace, name) dedup collapses
	// them, still two.
	cp.Spec.Services.Cinder = &c5c3v1alpha1.ServiceCinderSpec{
		Backends: []c5c3v1alpha1.CinderBackendEntry{{
			Name: "nfs1",
			Type: "NFS",
			NFS:  &c5c3v1alpha1.NFSShareSpec{Server: "nfs.example.com", Path: "/exports/cinder"},
		}},
	}
	g.Expect(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})).To(HaveLen(2),
		"a co-located Cinder shares Keystone's instances, so nothing new is enumerated")
}

// TestManagedInfraInstances_CinderDedicatedBackingServices verifies a Cinder that
// opts into a dedicated database is enumerated as its own instance (declared at
// the dedicated path) in the namespace the block-storage service occupies, while
// its still-shared cache dedups against Keystone's and keeps naming the shared
// block.
func TestManagedInfraInstances_CinderDedicatedBackingServices(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Namespace = "openstack"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Cinder: &c5c3v1alpha1.ServiceCinderSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{Name: "block"},
			Backends: []c5c3v1alpha1.CinderBackendEntry{{
				Name: "nfs1",
				Type: "NFS",
				NFS:  &c5c3v1alpha1.NFSShareSpec{Server: "nfs.example.com", Path: "/exports/cinder"},
			}},
			DedicatedBackingServices: &c5c3v1alpha1.CinderDedicatedBackingServicesSpec{
				Database: &commonv1.DatabaseSpec{
					ClusterRef:      &corev1.LocalObjectReference{Name: "cp-cinder-db"},
					Database:        "cinder",
					SecretRef:       commonv1.SecretRefSpec{Name: "cinder-db"},
					CredentialsMode: commonv1.CredentialsModeStatic,
					Replicas:        1,
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	byName := make(map[string]infraInstance, len(instances))
	for _, inst := range instances {
		byName[inst.kind+"/"+inst.name] = inst
	}
	g.Expect(byName).To(HaveKey("MariaDB/cp-cinder-db"))
	g.Expect(byName["MariaDB/cp-cinder-db"].declaredAt).To(
		Equal("spec.services.cinder.dedicatedBackingServices.database"),
	)
	g.Expect(byName["MariaDB/cp-cinder-db"].namespace).To(Equal("block"),
		"the backing services follow the service into its namespace")
	// Keystone still shares the ControlPlane database, and Cinder's own cache is
	// not dedicated, so it resolves to the shared cache materialized a second time
	// in the block namespace.
	g.Expect(byName).To(HaveKey("MariaDB/openstack-db"))
	g.Expect(byName).To(HaveKey("Memcached/openstack-memcached"))
	g.Expect(cinderCacheDeclaredAt(cp)).To(Equal("spec.infrastructure.cache"),
		"an undeclared dedicated cache keeps naming the shared block")
}

// infraInstanceKeys renders every enumerated instance as kind/namespace/name, so
// an assertion tells a shared instance in the ControlPlane's namespace from its
// copy in a service namespace of the same name.
func infraInstanceKeys(instances []infraInstance) []string {
	keys := make([]string, 0, len(instances))
	for _, inst := range instances {
		keys = append(keys, inst.kind+"/"+inst.namespace+"/"+inst.name)
	}
	return keys
}

// infraInstanceAt returns the enumerated instance under kind/namespace/name.
func infraInstanceAt(instances []infraInstance, key string) (infraInstance, bool) {
	for _, inst := range instances {
		if inst.kind+"/"+inst.namespace+"/"+inst.name == key {
			return inst, true
		}
	}
	return infraInstance{}, false
}

// TestManagedInfraInstances_NovaEnumeratedOnlyWhenDeclared pins the
// no-consumer-no-instance rule for Nova: an undeclared Nova enumerates nothing,
// a co-located declared Nova resolves to the SAME shared database and cache as
// Keystone, so the entries dedup away rather than provisioning a second set, and
// a Nova in a namespace of its own takes both classes into that namespace. One
// database instance covers both of the compute service's schemas.
func TestManagedInfraInstances_NovaEnumeratedOnlyWhenDeclared(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}
	shared := []string{"MariaDB/default/openstack-db", "Memcached/default/openstack-memcached"}

	// Without services.nova: only Keystone's shared database and cache.
	g.Expect(infraInstanceKeys(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{}))).To(ConsistOf(shared))

	// With services.nova sharing the ControlPlane's namespace: Nova resolves to
	// the same shared instances, so the (kind, namespace, name) dedup collapses
	// them.
	cp.Spec.Services.Nova = &c5c3v1alpha1.ServiceNovaSpec{}
	g.Expect(infraInstanceKeys(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{}))).To(ConsistOf(shared),
		"a co-located Nova shares Keystone's instances, so nothing new is enumerated")

	// In a namespace of its own, the shared instances are materialized a second
	// time beside the compute service, one database for both schemas.
	cp.Spec.Services.Nova.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{Name: "compute"}
	instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
	g.Expect(infraInstanceKeys(instances)).To(ConsistOf(append(shared,
		"MariaDB/compute/openstack-db", "Memcached/compute/openstack-memcached")))
	db, _ := infraInstanceAt(instances, "MariaDB/compute/openstack-db")
	g.Expect(db.declaredAt).To(Equal("spec.infrastructure.database"))
	cache, _ := infraInstanceAt(instances, "Memcached/compute/openstack-memcached")
	g.Expect(cache.declaredAt).To(Equal("spec.infrastructure.cache"))
}

// TestManagedInfraInstances_NovaDedicatedBackingServices verifies a Nova that
// opts into a dedicated database or cache enumerates it as its own instance,
// declared at the dedicated path, in the namespace the compute service occupies,
// while the class it did not dedicate is the shared instance materialized a
// second time in that namespace and keeps naming the shared block.
func TestManagedInfraInstances_NovaDedicatedBackingServices(t *testing.T) {
	novaPlane := func(dedicated *c5c3v1alpha1.NovaDedicatedBackingServicesSpec) *c5c3v1alpha1.ControlPlane {
		cp := managedInfraControlPlane()
		cp.Namespace = "openstack"
		cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
			Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
			Nova: &c5c3v1alpha1.ServiceNovaSpec{
				Namespace:                &c5c3v1alpha1.ServiceNamespaceSpec{Name: "compute"},
				DedicatedBackingServices: dedicated,
			},
		}
		return cp
	}

	t.Run("a dedicated database", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := novaPlane(&c5c3v1alpha1.NovaDedicatedBackingServicesSpec{
			Database: &commonv1.DatabaseSpec{
				ClusterRef:      &corev1.LocalObjectReference{Name: "cp-nova-db"},
				Database:        "nova",
				SecretRef:       commonv1.SecretRefSpec{Name: "nova-db"},
				CredentialsMode: commonv1.CredentialsModeStatic,
				Replicas:        1,
			},
		})
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
		g.Expect(infraInstanceKeys(instances)).To(ConsistOf(
			"MariaDB/openstack/openstack-db", "Memcached/openstack/openstack-memcached",
			"MariaDB/compute/cp-nova-db", "Memcached/compute/openstack-memcached",
		), "Keystone keeps the shared pair; Nova takes its dedicated database and a copy of the shared cache")
		db, _ := infraInstanceAt(instances, "MariaDB/compute/cp-nova-db")
		g.Expect(db.declaredAt).To(Equal("spec.services.nova.dedicatedBackingServices.database"))
		cache, _ := infraInstanceAt(instances, "Memcached/compute/openstack-memcached")
		g.Expect(cache.declaredAt).To(Equal("spec.infrastructure.cache"),
			"an undeclared dedicated cache keeps naming the shared block")
	})

	t.Run("a dedicated cache", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := novaPlane(&c5c3v1alpha1.NovaDedicatedBackingServicesSpec{
			Cache: &commonv1.CacheSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "cp-nova-cache"},
				Backend:    "dogpile.cache.pymemcache",
				Replicas:   1,
			},
		})
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		instances := r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{})
		g.Expect(infraInstanceKeys(instances)).To(ConsistOf(
			"MariaDB/openstack/openstack-db", "Memcached/openstack/openstack-memcached",
			"MariaDB/compute/openstack-db", "Memcached/compute/cp-nova-cache",
		))
		cache, _ := infraInstanceAt(instances, "Memcached/compute/cp-nova-cache")
		g.Expect(cache.declaredAt).To(Equal("spec.services.nova.dedicatedBackingServices.cache"))
		db, _ := infraInstanceAt(instances, "MariaDB/compute/openstack-db")
		g.Expect(db.declaredAt).To(Equal("spec.infrastructure.database"),
			"an undeclared dedicated database keeps naming the shared block")
	})
}

// --- per-service target clusters: the backing services follow the service ---

// placedInfraControlPlane places Horizon — and with it the cache it resolves to —
// on a target cluster, leaving Keystone and its own database and cache at home.
// The asymmetry is deliberate: the two local instances are enumerated FIRST, so a
// pass that resolved clusters lazily would already have written them by the time
// it reached the placed one.
func placedInfraControlPlane(targetCluster string) *c5c3v1alpha1.ControlPlane {
	cp := managedInfraControlPlane()
	cp.Namespace = "openstack"
	cp.Spec.Services = c5c3v1alpha1.ServicesSpec{
		Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
		Horizon: &c5c3v1alpha1.ServiceHorizonSpec{
			Namespace: &c5c3v1alpha1.ServiceNamespaceSpec{
				Name:      "dashboard",
				Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
			},
			TargetClusterRef: &commonv1.TargetClusterRefSpec{Name: targetCluster},
		},
	}
	return cp
}

// TestReconcileInfrastructure_PlacedBackingServicesLandOnTheTarget verifies a
// placed service's cache is provisioned on ITS cluster: that is where the
// mariadb-operator (here, the memcached operator) that has to act on the CR runs,
// and where the service's own pods have to reach it. The unplaced pair is
// untouched, so a ControlPlane that places one service keeps the rest at home.
func TestReconcileInfrastructure_PlacedBackingServicesLandOnTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := placedInfraControlPlane("remote-a")

	target := fake.NewClientBuilder().WithScheme(s).Build()
	resolver := &childrenResolver{children: target}
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: resolver,
	}

	_, err := r.reconcileInfrastructure(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resolver.names).To(Equal([]mcruntime.ClusterName{"remote-a"}),
		"one lookup per placed namespace, whatever that namespace hosts")

	// The dashboard's cache is on the target, recognizable by its labels alone.
	remote := &unstructured.Unstructured{}
	remote.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(target.Get(ctx, types.NamespacedName{
		Name: "openstack-memcached", Namespace: "dashboard",
	}, remote)).To(Succeed(), "the placed service's cache must be provisioned on its own cluster")
	g.Expect(remote.GetLabels()).To(Equal(remoteChildLabels(cp)))
	g.Expect(remote.GetOwnerReferences()).To(BeEmpty(),
		"an owner reference on the target cluster names a UID that cluster cannot resolve")

	athome := &unstructured.Unstructured{}
	athome.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(r.Client.Get(ctx, types.NamespacedName{
		Name: "openstack-memcached", Namespace: "dashboard",
	}, athome)).NotTo(Succeed(), "a placed instance must not be provisioned at home as well")

	// Keystone stayed home, so its database did too — owner-referenced, as ever.
	var mariadb mariadbv1alpha1.MariaDB
	g.Expect(r.Client.Get(ctx, types.NamespacedName{
		Name: "openstack-db", Namespace: "openstack",
	}, &mariadb)).To(Succeed())
	g.Expect(metav1.GetControllerOf(&mariadb)).NotTo(BeNil())
	g.Expect(target.Get(ctx, types.NamespacedName{
		Name: "openstack-db", Namespace: "openstack",
	}, &mariadbv1alpha1.MariaDB{})).NotTo(Succeed(),
		"an unplaced service's database must not reach the target cluster")
}

// TestReconcileInfrastructure_PlacedCacheReplicasReprojectOnTheTarget verifies a
// placed service's cache, owned on the target cluster through its labels alone,
// has spec.replicas re-projected there. It keeps its label set, gains no owner
// reference, and no copy of it appears at home.
func TestReconcileInfrastructure_PlacedCacheReplicasReprojectOnTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := placedInfraControlPlane("remote-a") // Cache.Replicas = 3

	target := fake.NewClientBuilder().WithScheme(s).
		WithObjects(seedMemcached("dashboard", remoteChildLabels(cp), ptr.To(int64(1)))).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: target},
	}

	_, err := r.reconcileInfrastructure(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())

	remote, replicas, found := getMemcached(g, target, "dashboard")
	g.Expect(found).To(BeTrue())
	g.Expect(replicas).To(Equal(int64(3)),
		"a placed cache must have spec.replicas reconciled on its own cluster")
	g.Expect(remote.GetLabels()).To(Equal(remoteChildLabels(cp)))
	g.Expect(remote.GetOwnerReferences()).To(BeEmpty(),
		"an owner reference on the target cluster names a UID that cluster cannot resolve")

	athome := &unstructured.Unstructured{}
	athome.SetGroupVersionKind(cache.MemcachedGVK)
	g.Expect(r.Client.Get(ctx, types.NamespacedName{
		Name: "openstack-memcached", Namespace: "dashboard",
	}, athome)).NotTo(Succeed(), "a placed instance must not be provisioned at home as well")
}

// TestReconcileInfrastructure_PlacedForeignCacheIsAdoptedReadOnly is the target
// cluster's half of the never-adopt guard: a Memcached already on the target
// under the placed cache's name, carrying none of the ownership labels, is
// adopted read-only there. It keeps its replica count, gains no labels and no
// owner reference, and is not claimed for the target-side teardown.
func TestReconcileInfrastructure_PlacedForeignCacheIsAdoptedReadOnly(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := placedInfraControlPlane("remote-a") // Cache.Replicas = 3

	target := fake.NewClientBuilder().WithScheme(s).
		WithObjects(seedMemcached("dashboard", nil, ptr.To(int64(1)))).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: target},
	}

	_, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	remote, replicas, _ := getMemcached(g, target, "dashboard")
	g.Expect(replicas).To(Equal(int64(1)),
		"an externally-provisioned cache on a target cluster must not have its replica count re-projected")
	g.Expect(remote.GetLabels()).To(BeEmpty(), "ownership must never be claimed over an instance we did not create")
	g.Expect(remote.GetOwnerReferences()).To(BeEmpty())
}

// TestReconcileInfrastructure_UnresolvableTargetProvisionsNothing covers the
// cluster that does not resolve. The proof is what did NOT happen at home: the
// ControlPlane's own database and cache are enumerated before the placed cache, so
// finding them absent is what shows every cluster is resolved before the first
// write rather than one instance at a time.
func TestReconcileInfrastructure_UnresolvableTargetProvisionsNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := placedInfraControlPlane("remote-a")

	target := fake.NewClientBuilder().WithScheme(s).Build()
	r := &ControlPlaneReconciler{
		Client:   fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build(),
		Scheme:   s,
		Resolver: &childrenResolver{children: target, err: mcruntime.ErrClusterNotFound},
	}

	res, err := r.reconcileInfrastructure(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred(), "an unregistered cluster is a state to wait out, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	for name, c := range map[string]client.Client{"management": r.Client, "target": target} {
		var databases mariadbv1alpha1.MariaDBList
		g.Expect(c.List(ctx, &databases)).To(Succeed())
		g.Expect(databases.Items).To(BeEmpty(), "no database may be provisioned on the %s cluster", name)

		caches := &unstructured.UnstructuredList{}
		caches.SetGroupVersionKind(cache.MemcachedGVK)
		g.Expect(c.List(ctx, caches)).To(Succeed())
		g.Expect(caches.Items).To(BeEmpty(), "no cache may be provisioned on the %s cluster", name)
	}
}

// --- shared messaging bus (issue #895) ---

// managedMessagingControlPlane builds a ControlPlane whose database and cache are
// brownfield and whose spec.infrastructure.messaging is in managed mode. Neither
// brownfield block provisions anything, so the enumeration and the readiness
// assertions below see exactly one instance: the message bus.
func managedMessagingControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := managedInfraControlPlane()
	cp.Spec.Infrastructure.Database = commonv1.DatabaseSpec{
		Host:      "db.example.com",
		Database:  "keystone",
		SecretRef: commonv1.SecretRefSpec{Name: "keystone-db"},
	}
	cp.Spec.Infrastructure.Cache = commonv1.CacheSpec{
		Servers: []string{"memcached.example.com:11211"},
		Backend: "dogpile.cache.pymemcache",
	}
	cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "openstack-rabbitmq"},
		Replicas:   1,
	}
	return cp
}

// rabbitmqWithConditions builds a RabbitmqCluster child carrying conds under
// status.conditions, or no conditions list at all when conds is nil. Its
// spec.replicas matches managedMessagingControlPlane's declared count, so a
// readiness test exercises the read path without the ensure pass writing first.
func rabbitmqWithConditions(name, ns string, conds []interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	u.SetName(name)
	u.SetNamespace(ns)
	_ = unstructured.SetNestedField(u.Object, int64(1), "spec", "replicas")
	if conds != nil {
		_ = unstructured.SetNestedSlice(u.Object, conds, "status", "conditions")
	}
	return u
}

// rabbitmqInstances returns the RabbitmqCluster entries of an enumeration, so a
// test can assert on the bus without restating the database and cache entries.
func rabbitmqInstances(instances []infraInstance) []infraInstance {
	var out []infraInstance
	for _, inst := range instances {
		if inst.kind == "RabbitmqCluster" {
			out = append(out, inst)
		}
	}
	return out
}

// TestManagedInfraInstances_MessagingNilAndBrownfieldProvisionNothing pins the
// two shapes that own no broker: an absent block (messaging is opt-in, the
// defaulting webhook never materializes it) and a brownfield one pointing at a
// transport-URL Secret. Neither may enumerate a RabbitmqCluster, because there is
// nothing to provision and nothing to gate InfrastructureReady on.
func TestManagedInfraInstances_MessagingNilAndBrownfieldProvisionNothing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		messaging *commonv1.MessagingSpec
	}{
		{name: "no messaging block at all", messaging: nil},
		{
			name: "brownfield messaging points at an external broker",
			messaging: &commonv1.MessagingSpec{
				SecretRef: &commonv1.SecretRefSpec{Name: "bus-url", Key: "transport_url"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			s := infraTestScheme(t)
			cp := managedMessagingControlPlane()
			cp.Spec.Infrastructure.Messaging = tc.messaging
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			g.Expect(rabbitmqInstances(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{}))).To(BeEmpty(),
				"nothing to provision, so no RabbitmqCluster may be enumerated")
		})
	}
}

// TestManagedInfraInstances_MessagingEnumeratedAtHome pins the rule that sets the
// bus apart from the database and the cache: it is enumerated at the
// ControlPlane's OWN namespace regardless of who consumes it. A ControlPlane
// declaring no service at all still gets its broker, and a ControlPlane whose
// Keystone is placed in another namespace keeps the broker at home while the
// database and cache follow the service.
func TestManagedInfraInstances_MessagingEnumeratedAtHome(t *testing.T) {
	t.Run("declared with no service consuming it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedMessagingControlPlane()
		cp.Spec.Services = c5c3v1alpha1.ServicesSpec{}
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		buses := rabbitmqInstances(r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{}))
		g.Expect(buses).To(HaveLen(1), "a declared managed bus is wanted even with services: {}")
		g.Expect(buses[0].name).To(Equal("openstack-rabbitmq"))
		g.Expect(buses[0].namespace).To(Equal(cp.Namespace))
		g.Expect(buses[0].declaredAt).To(Equal("spec.infrastructure.messaging"))
	})

	t.Run("the bus stays at home while the database and cache follow Keystone", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := splitNamespaceControlPlane()
		cp.Spec.Infrastructure.Messaging = &commonv1.MessagingSpec{
			ClusterRef: &corev1.LocalObjectReference{Name: "openstack-rabbitmq"},
			Replicas:   1,
		}
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		type placement struct{ kind, name, namespace string }
		var got []placement
		for _, inst := range r.managedInfraInstances(cp, c5c3v1alpha1.SizingSpec{}) {
			got = append(got, placement{inst.kind, inst.name, inst.namespace})
		}
		g.Expect(got).To(ConsistOf(
			placement{"MariaDB", "openstack-db", "identity"},
			placement{"Memcached", "openstack-memcached", "identity"},
			placement{"Memcached", "openstack-memcached", "dashboard"},
			placement{"RabbitmqCluster", "openstack-rabbitmq", "openstack"},
		), "the bus belongs to the ControlPlane, not to the namespace Keystone was placed in")
	})
}

// TestEnsureRabbitMQ_CreatesOwnedClusterFromSpec verifies the fresh-create
// projection: a RabbitmqCluster named after clusterRef, owned by the
// ControlPlane, carrying the declared replica count. A zero count is only
// reachable when CRD validation was bypassed, and is floored to the default
// rather than creating a broker with no pods. A freshly created cluster reports
// no conditions, so readiness must come back false.
func TestEnsureRabbitMQ_CreatesOwnedClusterFromSpec(t *testing.T) {
	for _, tc := range []struct {
		name         string
		replicas     int32
		wantReplicas int64
	}{
		{name: "the declared single replica is projected", replicas: 1, wantReplicas: 1},
		{
			name:         "a bypassed zero count is floored to the default",
			replicas:     0,
			wantReplicas: int64(infraRabbitMQReplicasDefault),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			s := infraTestScheme(t)
			cp := managedMessagingControlPlane()
			cp.Spec.Infrastructure.Messaging.Replicas = tc.replicas
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			ready, err := r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ready).To(BeFalse(), "a cluster without conditions is not ready")

			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
			g.Expect(c.Get(ctx, types.NamespacedName{
				Name: "openstack-rabbitmq", Namespace: cp.Namespace,
			}, u)).To(Succeed(), "the RabbitmqCluster must be created in the ControlPlane's namespace")
			g.Expect(u.GroupVersionKind()).To(Equal(messaging.RabbitmqClusterGVK))

			replicas, found, nerr := unstructured.NestedInt64(u.Object, "spec", "replicas")
			g.Expect(nerr).NotTo(HaveOccurred())
			g.Expect(found).To(BeTrue(), "spec.replicas must be projected")
			g.Expect(replicas).To(Equal(tc.wantReplicas))
			g.Expect(metav1.IsControlledBy(u, cp)).To(BeTrue(),
				"the bus must be controller-owned so it is torn down with the ControlPlane")
		})
	}
}

// TestEnsureRabbitMQ_OwnedReconcilesReplicasAndSizing verifies the projection
// onto an OWNED cluster: the replica count is corrected back to the declared
// one, resources the sizing does not set are removed so the operator's default
// applies again, and every field the ControlPlane does not project is left where
// the platform put it. Image and tls are site-specific hardening, so
// re-asserting a default over them would silently downgrade a tuned broker.
func TestEnsureRabbitMQ_OwnedReconcilesReplicasAndSizing(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := managedMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging.Replicas = 3

	owned := &unstructured.Unstructured{}
	owned.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	owned.SetName("openstack-rabbitmq")
	owned.SetNamespace(cp.Namespace)
	g.Expect(unstructured.SetNestedField(owned.Object, int64(1), "spec", "replicas")).To(Succeed())
	g.Expect(unstructured.SetNestedField(owned.Object, "x", "spec", "image")).To(Succeed())
	g.Expect(unstructured.SetNestedField(owned.Object, "1", "spec", "resources", "requests", "cpu")).To(Succeed())
	g.Expect(unstructured.SetNestedField(owned.Object, "t", "spec", "tls", "secretName")).To(Succeed())
	g.Expect(controllerutil.SetControllerReference(cp, owned, s)).To(Succeed())

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, owned).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
	g.Expect(err).NotTo(HaveOccurred())

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	g.Expect(c.Get(ctx, types.NamespacedName{
		Name: "openstack-rabbitmq", Namespace: cp.Namespace,
	}, u)).To(Succeed())

	replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
	g.Expect(replicas).To(Equal(int64(3)), "an owned bus must have spec.replicas reconciled")

	image, _, _ := unstructured.NestedString(u.Object, "spec", "image")
	g.Expect(image).To(Equal("x"), "spec.image is not projected and must survive")
	_, found, _ := unstructured.NestedMap(u.Object, "spec", "resources")
	g.Expect(found).To(BeFalse(), "resources the sizing does not set are removed, so the operator default applies")
	tlsSecret, _, _ := unstructured.NestedString(u.Object, "spec", "tls", "secretName")
	g.Expect(tlsSecret).To(Equal("t"), "spec.tls is not projected and must survive")
}

// TestEnsureRabbitMQ_OwnedScaleDownRecreates pins the asymmetric half of the
// re-projection ONCE AUTHORISED: a declared count BELOW the owned cluster's is
// converged by deleting the CR, not by writing the lower value onto it. The
// RabbitMQ Cluster Operator refuses an in-place shrink, so an Update would leave
// the declared size and the running broker permanently divergent behind a True
// AllReplicasReady. The next pass takes the NotFound branch and recreates the
// cluster at the declared size, which is also the only exit from an oversized bus
// on a cluster that cannot schedule its pods. The recreate is destructive, so it
// only runs with messagingRecreateAllowedAnnotation set — the sibling test below
// pins the refusal without it.
func TestEnsureRabbitMQ_OwnedScaleDownRecreates(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := managedMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging.Replicas = 1
	cp.Annotations = map[string]string{messagingRecreateAllowedAnnotation: "true"}

	owned := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, []interface{}{
		map[string]interface{}{"type": "AllReplicasReady", "status": "True"},
	})
	g.Expect(unstructured.SetNestedField(owned.Object, int64(3), "spec", "replicas")).To(Succeed())
	g.Expect(controllerutil.SetControllerReference(cp, owned, s)).To(Succeed())

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, owned).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	ready, err := r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ready).To(BeFalse(),
		"readiness must not be gated on the cluster that is going away, even though it still reports AllReplicasReady")

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	err = c.Get(ctx, types.NamespacedName{Name: "openstack-rabbitmq", Namespace: cp.Namespace}, u)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"the oversized owned cluster must be deleted, not updated to a count the operator ignores")

	// The next pass recreates it at the declared size.
	ready, err = r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ready).To(BeFalse(), "a freshly created cluster reports no conditions")
	g.Expect(c.Get(ctx, types.NamespacedName{
		Name: "openstack-rabbitmq", Namespace: cp.Namespace,
	}, u)).To(Succeed())
	replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
	g.Expect(replicas).To(Equal(int64(1)), "the recreated bus must carry the declared count")
}

// TestEnsureRabbitMQ_OwnedScaleDownRefusedWithoutOptIn pins the gate in front of
// that recreate. The shrink destroys the broker's volumes and with them every
// durable queue and unacked message, and it needs no deliberate act to reach the
// reconciler: replicas carries a schema default of 3, so a GitOps commit that
// merely DROPS the line off a ControlPlane running 5 is defaulted back to 3 and
// arrives here as a scale-down nobody typed. Without
// messagingRecreateAllowedAnnotation the pass must refuse it — the live broker
// stays untouched at its current size and the divergence surfaces as an error
// naming the annotation, which reconcileInfrastructure reports as
// InfrastructureReady False / RabbitMQError.
func TestEnsureRabbitMQ_OwnedScaleDownRefusedWithoutOptIn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		annotation map[string]string
	}{
		{name: "no annotation at all", annotation: nil},
		{name: "annotation explicitly false", annotation: map[string]string{messagingRecreateAllowedAnnotation: "false"}},
		{name: "annotation not parseable as a bool", annotation: map[string]string{messagingRecreateAllowedAnnotation: "yes please"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			s := infraTestScheme(t)
			cp := managedMessagingControlPlane()
			// The accident the gate exists for: the declared count is Standard's,
			// reached by dropping the replicas line off a broker running 5.
			cp.Spec.Infrastructure.Messaging.Replicas = 3
			cp.Annotations = tc.annotation

			owned := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, []interface{}{
				map[string]interface{}{"type": "AllReplicasReady", "status": "True"},
			})
			g.Expect(unstructured.SetNestedField(owned.Object, int64(5), "spec", "replicas")).To(Succeed())
			g.Expect(controllerutil.SetControllerReference(cp, owned, s)).To(Succeed())

			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, owned).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			ready, err := r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
			g.Expect(ready).To(BeFalse(), "an unconverged bus is not ready")
			g.Expect(err).To(HaveOccurred(), "an unauthorised shrink must not be converged silently")
			g.Expect(err.Error()).To(ContainSubstring(messagingRecreateAllowedAnnotation),
				"the error must name the annotation that authorises the recreate")

			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
			g.Expect(c.Get(ctx, types.NamespacedName{
				Name: "openstack-rabbitmq", Namespace: cp.Namespace,
			}, u)).To(Succeed(), "the broker must survive an unauthorised shrink")
			g.Expect(u.GetDeletionTimestamp()).To(BeNil(), "the broker must not even be marked for deletion")
			replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
			g.Expect(replicas).To(Equal(int64(5)), "the running count must be left where it is")
		})
	}
}

// TestEnsureRabbitMQ_TerminatingChildIsNotReady pins the readiness read against a
// broker that is being destroyed. The RabbitMQ Cluster Operator holds a finalizer
// on its CRs, so a deleted RabbitmqCluster lingers in Terminating with its
// spec.replicas AND its status.conditions intact — AllReplicasReady still reads
// True on a bus whose StatefulSet and Secrets are going away. Nothing in the
// replica comparison catches that: an authorised scale-down that is reverted
// before the finalizer clears lands on desired == current, so neither the
// shrink branch nor the re-projection fires and the fall-through would report the
// dying broker ready, opening the projection gate every consuming service keys on
// InfrastructureReady against a bus that is mid-teardown.
func TestEnsureRabbitMQ_TerminatingChildIsNotReady(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := managedMessagingControlPlane()
	cp.Spec.Infrastructure.Messaging.Replicas = 3

	terminating := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, []interface{}{
		map[string]interface{}{"type": "AllReplicasReady", "status": "True"},
	})
	g.Expect(unstructured.SetNestedField(terminating.Object, int64(3), "spec", "replicas")).To(Succeed())
	terminating.SetFinalizers([]string{"deletion.finalizers.rabbitmqclusters.rabbitmq.com"})
	deletedAt := metav1.Now()
	terminating.SetDeletionTimestamp(&deletedAt)
	g.Expect(controllerutil.SetControllerReference(cp, terminating, s)).To(Succeed())

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, terminating).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	ready, err := r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ready).To(BeFalse(),
		"a terminating broker still reports AllReplicasReady, but readiness must never be gated on a bus that is going away")
}

// TestEnsureRabbitMQ_AdoptsForeignReadOnly verifies the adoption path: a
// RabbitmqCluster the ControlPlane did not create keeps its own replica count,
// gains no owner reference (deleting the ControlPlane must never cascade into a
// broker the platform provisioned), and is still read for readiness.
func TestEnsureRabbitMQ_AdoptsForeignReadOnly(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := managedMessagingControlPlane()

	foreign := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, []interface{}{
		map[string]interface{}{"type": "AllReplicasReady", "status": "True"},
	})
	g.Expect(unstructured.SetNestedField(foreign.Object, int64(5), "spec", "replicas")).To(Succeed())

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, foreign).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	ready, err := r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ready).To(BeTrue(), "an adopted cluster is still read for readiness")

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
	g.Expect(c.Get(ctx, types.NamespacedName{
		Name: "openstack-rabbitmq", Namespace: cp.Namespace,
	}, u)).To(Succeed())
	replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
	g.Expect(replicas).To(Equal(int64(5)), "a foreign broker must not be reshaped to the declared count")
	g.Expect(u.GetOwnerReferences()).To(BeEmpty(),
		"must not claim GC ownership of a pre-existing broker")
}

// TestEnsureRabbitMQ_AdoptsLabelledForeignReadOnly pins why the bus gates on
// IsControlledBy alone rather than isControlPlaneChild, as ensureMemcached does.
// A broker in the ControlPlane's own namespace that carries our ownership labels
// but no owner reference is one this operator never creates, so it is adopted
// read-only: never grown, and never shrunk, even with
// messagingRecreateAllowedAnnotation opening the delete-and-recreate that would
// otherwise bring it back empty, without a queue or message on it.
func TestEnsureRabbitMQ_AdoptsLabelledForeignReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas int64
	}{
		{name: "above the declared count", replicas: 5},
		{name: "below the declared count", replicas: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			s := infraTestScheme(t)
			cp := managedMessagingControlPlane()
			cp.Spec.Infrastructure.Messaging.Replicas = 3
			cp.Annotations = map[string]string{messagingRecreateAllowedAnnotation: "true"}

			foreign := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, []interface{}{
				map[string]interface{}{"type": "AllReplicasReady", "status": "True"},
			})
			foreign.SetLabels(controlPlaneChildLabels(cp))
			g.Expect(unstructured.SetNestedField(foreign.Object, tc.replicas, "spec", "replicas")).To(Succeed())

			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, foreign).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			ready, err := r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ready).To(BeTrue(), "an adopted cluster is still read for readiness")

			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
			g.Expect(c.Get(ctx, types.NamespacedName{
				Name: "openstack-rabbitmq", Namespace: cp.Namespace,
			}, u)).To(Succeed(), "a broker this operator did not create must never be deleted")
			replicas, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
			g.Expect(replicas).To(Equal(tc.replicas), "a labelled foreign broker must not be reshaped to the declared count")
			g.Expect(u.GetOwnerReferences()).To(BeEmpty(),
				"must not claim GC ownership of a pre-existing broker")
		})
	}
}

// failingRabbitmqGet returns interceptor funcs whose Get fails for the
// RabbitmqCluster kind alone, so a test can drive the non-NotFound Get arm
// without disturbing the ControlPlane reads around it. It is the shape a cluster
// missing the RabbitmqCluster CRD takes: the Get comes back with an error that is
// not NotFound.
func failingRabbitmqGet(sentinel error) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == "RabbitmqCluster" {
				return sentinel
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
}

// TestEnsureRabbitMQ_GetErrorIsWrapped pins the fail-closed read: a Get that is
// not NotFound (a cluster without the RabbitmqCluster CRD answers with a
// meta.NoKindMatchError) is returned wrapped, naming the read that failed and
// keeping the cause unwrappable.
func TestEnsureRabbitMQ_GetErrorIsWrapped(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := managedMessagingControlPlane()
	sentinel := errors.New("no matches for kind \"RabbitmqCluster\"")

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).
		WithInterceptorFuncs(failingRabbitmqGet(sentinel)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	ready, err := r.ensureRabbitMQ(ctx, c, cp, cp.Spec.Infrastructure.Messaging, nil, cp.Namespace)
	g.Expect(ready).To(BeFalse())
	g.Expect(err).To(HaveOccurred())
	g.Expect(strings.HasPrefix(err.Error(), `getting RabbitmqCluster "openstack-rabbitmq": `)).To(BeTrue(),
		"the wrapped error must name the read that failed, got %q", err.Error())
	g.Expect(errors.Is(err, sentinel)).To(BeTrue(), "the cause must stay unwrappable")
}

// TestReconcileInfrastructure_MessagingGetErrorSurfacesRabbitMQError carries the
// wrapped read failure up to the condition: InfrastructureReady goes False with
// the class-level RabbitMQError reason and a message naming the instance and the
// spec path it was declared at, and the error is returned so the pass is retried
// with backoff rather than requeued on the polling interval.
func TestReconcileInfrastructure_MessagingGetErrorSurfacesRabbitMQError(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := infraTestScheme(t)
	cp := managedMessagingControlPlane()
	sentinel := errors.New("boom")

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).
		WithInterceptorFuncs(failingRabbitmqGet(sentinel)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileInfrastructure(ctx, cp)
	g.Expect(errors.Is(err, sentinel)).To(BeTrue(), "the ensure failure must reach the caller")

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("RabbitMQError"))
	g.Expect(cond.Message).To(Equal(
		`ensuring RabbitmqCluster "openstack-rabbitmq" in namespace "default" ` +
			`(spec.infrastructure.messaging): getting RabbitmqCluster "openstack-rabbitmq": boom`,
	))
}

// TestReconcileInfrastructure_MessagingReadinessOnAllReplicasReady pins which
// condition the gate reads. The RabbitMQ Cluster Operator publishes no Ready
// condition, so AllReplicasReady is what InfrastructureReady follows: any other
// condition, an empty list, and a malformed entry all leave the control plane
// waiting on WaitingForMessaging.
func TestReconcileInfrastructure_MessagingReadinessOnAllReplicasReady(t *testing.T) {
	for _, tc := range []struct {
		name  string
		conds []interface{}
		ready bool
	}{
		{
			name:  "AllReplicasReady True is what the gate follows",
			conds: []interface{}{map[string]interface{}{"type": "AllReplicasReady", "status": "True"}},
			ready: true,
		},
		{
			name:  "ClusterAvailable alone is not readiness",
			conds: []interface{}{map[string]interface{}{"type": "ClusterAvailable", "status": "True"}},
		},
		{name: "a cluster that reports no conditions at all", conds: nil},
		{
			name:  "a malformed conditions entry is not readiness",
			conds: []interface{}{"AllReplicasReady=True"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			s := infraTestScheme(t)
			cp := managedMessagingControlPlane()
			bus := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, tc.conds)
			g.Expect(controllerutil.SetControllerReference(cp, bus, s)).To(Succeed())

			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, bus).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			res, err := r.reconcileInfrastructure(ctx, cp)
			g.Expect(err).NotTo(HaveOccurred())

			cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
			g.Expect(cond).NotTo(BeNil())
			if tc.ready {
				g.Expect(res).To(Equal(ctrl.Result{}))
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(cond.Reason).To(Equal("InfrastructureReady"))
				return
			}
			g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("WaitingForMessaging"))
			g.Expect(cond.Message).To(Equal(
				`RabbitmqCluster "openstack-rabbitmq" in namespace "default" ` +
					`(spec.infrastructure.messaging) is not ready`,
			))
		})
	}
}

// TestUnstructuredConditionTrue covers the shared condition reader the Memcached
// and RabbitmqCluster gates both go through: it answers for the requested type
// alone, and every shape that is not a True entry of that type reads as false
// rather than erroring, so a converging child requeues.
func TestUnstructuredConditionTrue(t *testing.T) {
	withConditions := func(conds []interface{}) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
		if conds != nil {
			_ = unstructured.SetNestedSlice(u.Object, conds, "status", "conditions")
		}
		return u
	}

	for _, tc := range []struct {
		name  string
		conds []interface{}
		want  bool
	}{
		{
			name:  "the requested type reports True",
			conds: []interface{}{map[string]interface{}{"type": "AllReplicasReady", "status": "True"}},
			want:  true,
		},
		{
			name:  "the requested type reports False",
			conds: []interface{}{map[string]interface{}{"type": "AllReplicasReady", "status": "False"}},
		},
		{
			name:  "another type reports True",
			conds: []interface{}{map[string]interface{}{"type": "ClusterAvailable", "status": "True"}},
		},
		{name: "no conditions list at all", conds: nil},
		{name: "a malformed conditions entry", conds: []interface{}{"AllReplicasReady=True"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(unstructuredConditionTrue(withConditions(tc.conds), "AllReplicasReady")).To(Equal(tc.want))
		})
	}

	t.Run("unstructuredReady still answers for the Ready specialisation", func(t *testing.T) {
		g := NewGomegaWithT(t)
		g.Expect(unstructuredReady(readyMemcached("openstack-memcached", "default"))).To(BeTrue())
	})
}

// minimalWithPlacement is the Minimal sizing plus a top-level node selector and
// priority class, the placement every backing service with a pod template
// falls back to.
func minimalWithPlacement() c5c3v1alpha1.SizingSpec {
	s := c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileMinimal)
	s.NodeSelector = map[string]string{"pool": "infra"}
	s.PriorityClassName = ptr.To("infra-critical")
	return s
}

// mariadbUpdateInterceptor counts every MariaDB Update in *updates and fails it
// with err when err is non-nil.
func mariadbUpdateInterceptor(updates *int, err error) interceptor.Funcs {
	return interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*mariadbv1alpha1.MariaDB); ok {
				*updates++
				if err != nil {
					return err
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	}
}

func getMariaDB(g Gomega, c client.Client, namespace string) *mariadbv1alpha1.MariaDB {
	m := &mariadbv1alpha1.MariaDB{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Name: "openstack-db", Namespace: namespace}, m)).To(Succeed())
	return m
}

func TestEnsureMariaDB_Sizing(t *testing.T) {
	t.Run("Minimal creates a sized single-instance MariaDB", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane() // replicas and storageSize unset
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database,
			databaseSizing(minimalWithPlacement()), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.Replicas).To(Equal(int32(1)))
		g.Expect(m.Spec.Galera.Enabled).To(BeFalse())
		g.Expect(m.Spec.Storage.Size.String()).To(Equal("512Mi"))
		g.Expect(m.Spec.Resources.Requests.Cpu().String()).To(Equal("65m"))
		g.Expect(m.Spec.Resources.Limits.Memory().String()).To(Equal("1Gi"))
		g.Expect(m.Spec.NodeSelector).To(Equal(map[string]string{"pool": "infra"}))
		g.Expect(m.Spec.PriorityClassName).To(Equal(ptr.To("infra-critical")))
	})

	t.Run("a nil sizing creates what it always did", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.Replicas).To(Equal(infraMariaDBReplicasDefault))
		g.Expect(m.Spec.Storage.Size.String()).To(Equal(infraMariaDBStorageSizeDefault))
		g.Expect(m.Spec.Resources).To(BeNil())
		g.Expect(m.Spec.NodeSelector).To(BeNil())
		g.Expect(m.Spec.Tolerations).To(BeNil())
		g.Expect(m.Spec.PriorityClassName).To(BeNil())
	})

	t.Run("an explicit count and size win over the sizing", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		cp.Spec.Infrastructure.Database.Replicas = 3
		cp.Spec.Infrastructure.Database.StorageSize = "10Gi"
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database,
			databaseSizing(minimalWithPlacement()), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.Replicas).To(Equal(int32(3)))
		g.Expect(m.Spec.Storage.Size.String()).To(Equal("10Gi"))
	})

	// seedOwned is a live single-instance MariaDB this ControlPlane owns, sized
	// at a 2Gi memory limit.
	seedOwned := func(g Gomega, s *runtime.Scheme, cp *c5c3v1alpha1.ControlPlane) *mariadbv1alpha1.MariaDB {
		size := resource.MustParse("512Mi")
		m := &mariadbv1alpha1.MariaDB{
			ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: cp.Namespace},
			Spec: mariadbv1alpha1.MariaDBSpec{
				Replicas: 1,
				Galera:   &mariadbv1alpha1.Galera{Enabled: false},
				Storage:  mariadbv1alpha1.Storage{Size: &size},
			},
		}
		m.Spec.Resources = &mariadbv1alpha1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
		}
		g.Expect(controllerutil.SetControllerReference(cp, m, s)).To(Succeed())
		return m
	}

	t.Run("an owned MariaDB is re-asserted with one Update", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		cp.Spec.Infrastructure.Database.Replicas = 1
		updates := 0
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seedOwned(g, s, cp)).
			WithInterceptorFuncs(mariadbUpdateInterceptor(&updates, nil)).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}
		sizing := databaseSizing(minimalWithPlacement())

		_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, sizing, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(updates).To(Equal(1))
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.Resources.Limits.Memory().String()).To(Equal("1Gi"))
		g.Expect(m.Spec.NodeSelector).To(Equal(map[string]string{"pool": "infra"}))

		// A second pass finds nothing to change and writes nothing.
		_, err = r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, sizing, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(updates).To(Equal(1))

		// Clearing the sizing clears the owned MariaDB's resources and placement.
		_, err = r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(updates).To(Equal(2))
		m = getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.Resources).To(BeNil())
		g.Expect(m.Spec.NodeSelector).To(BeNil())
		g.Expect(m.Spec.PriorityClassName).To(BeNil())
	})

	t.Run("an adopted MariaDB is left untouched", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		foreign := seedOwned(g, s, cp)
		foreign.OwnerReferences = nil
		updates := 0
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, foreign).
			WithInterceptorFuncs(mariadbUpdateInterceptor(&updates, nil)).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database,
			databaseSizing(minimalWithPlacement()), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(updates).To(BeZero())
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.Resources.Limits.Memory().String()).To(Equal("2Gi"))
	})

	t.Run("an Update failure is wrapped", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		cp.Spec.Infrastructure.Database.Replicas = 1
		sentinel := errors.New("update rejected")
		updates := 0
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seedOwned(g, s, cp)).
			WithInterceptorFuncs(mariadbUpdateInterceptor(&updates, sentinel)).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		ready, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database,
			databaseSizing(minimalWithPlacement()), cp.Namespace)
		g.Expect(ready).To(BeFalse())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(HavePrefix(`updating owned MariaDB "openstack-db": `))
		g.Expect(errors.Is(err, sentinel)).To(BeTrue())
	})
}

// wantMariaDBPodSecurityContext is the pod context the restricted profile
// admits a MariaDB pod with, spelled out apart from the production helper.
func wantMariaDBPodSecurityContext() *mariadbv1alpha1.PodSecurityContext {
	return &mariadbv1alpha1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		RunAsUser:      ptr.To(int64(999)),
		RunAsGroup:     ptr.To(int64(999)),
		FSGroup:        ptr.To(int64(999)),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// wantMariaDBContainerSecurityContext is the container context the restricted
// profile asks of every MariaDB container.
func wantMariaDBContainerSecurityContext() *mariadbv1alpha1.SecurityContext {
	return &mariadbv1alpha1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// ownedGaleraMariaDB is a live 3-replica Galera MariaDB that carries the pod,
// mariadb and agent contexts, a defaulted agent port, SST method and applier
// thread count, the required hostname anti-affinity and a budget of one pod,
// and the given init image without an init context.
func ownedGaleraMariaDB(initImage string) *mariadbv1alpha1.MariaDB {
	size := resource.MustParse("512Mi")
	m := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db"},
		Spec: mariadbv1alpha1.MariaDBSpec{
			Replicas: 3,
			Storage:  mariadbv1alpha1.Storage{Size: &size},
			Galera: &mariadbv1alpha1.Galera{
				Enabled: true,
				GaleraSpec: mariadbv1alpha1.GaleraSpec{
					SST: mariadbv1alpha1.SSTMariaBackup,
					Agent: mariadbv1alpha1.Agent{
						ContainerTemplate: mariadbv1alpha1.ContainerTemplate{
							SecurityContext: wantMariaDBContainerSecurityContext(),
						},
						Port: 5555,
					},
					InitContainer:  mariadbv1alpha1.InitContainer{Image: initImage},
					ReplicaThreads: 1,
				},
			},
		},
	}
	m.Spec.PodSecurityContext = wantMariaDBPodSecurityContext()
	m.Spec.SecurityContext = wantMariaDBContainerSecurityContext()
	m.Spec.Affinity = wantMariaDBAffinity(m.Name, c5c3v1alpha1.AntiAffinityRequired)
	m.Spec.PodDisruptionBudget = wantMariaDBBudget(intstr.FromInt32(1))
	return m
}

// newEnsureMariaDBPass builds a ControlPlane whose database declares replicas
// and a fake client holding it and seed (if any) as an owned live MariaDB, with
// every MariaDB Update failing with updateErr when it is non-nil. It returns the
// reconciler, the client, the ControlPlane, the count of MariaDB Updates, and a
// func that runs one ensureMariaDB pass with sizing.
func newEnsureMariaDBPass(
	t *testing.T, g Gomega, replicas int32, sizing *c5c3v1alpha1.DatabaseSizingSpec,
	seed *mariadbv1alpha1.MariaDB, updateErr error,
) (*ControlPlaneReconciler, client.Client, *c5c3v1alpha1.ControlPlane, *int, func() (bool, error)) {
	t.Helper()
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	cp.Spec.Infrastructure.Database.Replicas = replicas
	objs := []client.Object{cp}
	if seed != nil {
		seed.Namespace = cp.Namespace
		g.Expect(controllerutil.SetControllerReference(cp, seed, s)).To(Succeed())
		objs = append(objs, seed)
	}
	updates := 0
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithInterceptorFuncs(mariadbUpdateInterceptor(&updates, updateErr)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}
	pass := func() (bool, error) {
		return r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, sizing, cp.Namespace)
	}
	return r, c, cp, &updates, pass
}

// TestEnsureMariaDB_RestrictedSecurity pins the restricted security contexts
// on the MariaDB a ControlPlane owns: written on create, re-asserted on drift
// with one Update, and never written beside a Galera init image the
// mariadb-operator has not defaulted yet, because an init context there would
// stop the controller from defaulting the image at all.
func TestEnsureMariaDB_RestrictedSecurity(t *testing.T) {
	// ensure runs one ensureMariaDB pass over a ControlPlane whose database
	// declares replicas, with seed (if any) as an owned live MariaDB, and returns
	// the reconciler, the client, the ControlPlane and the count of MariaDB
	// Updates so far.
	ensure := func(
		t *testing.T, g Gomega, replicas int32, seed *mariadbv1alpha1.MariaDB,
	) (*ControlPlaneReconciler, client.Client, *c5c3v1alpha1.ControlPlane, *int) {
		t.Helper()
		r, c, cp, updates, pass := newEnsureMariaDBPass(t, g, replicas, nil, seed, nil)
		_, err := pass()
		g.Expect(err).NotTo(HaveOccurred())
		return r, c, cp, updates
	}
	t.Run("a fresh single-instance MariaDB carries the pod and mariadb contexts only", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, c, cp, _ := ensure(t, g, 1, nil)
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.PodSecurityContext).To(Equal(wantMariaDBPodSecurityContext()))
		g.Expect(m.Spec.SecurityContext).To(Equal(wantMariaDBContainerSecurityContext()))
		g.Expect(m.Spec.Galera.Enabled).To(BeFalse())
		g.Expect(m.Spec.Galera.Agent.SecurityContext).To(BeNil(), "a single instance runs no Galera agent")
		g.Expect(m.Spec.Galera.InitContainer.SecurityContext).To(BeNil(), "a single instance runs no Galera init")
	})

	t.Run("a fresh Galera MariaDB carries the agent context and a zero init container", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, c, cp, _ := ensure(t, g, 3, nil)
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.PodSecurityContext).To(Equal(wantMariaDBPodSecurityContext()))
		g.Expect(m.Spec.SecurityContext).To(Equal(wantMariaDBContainerSecurityContext()))
		g.Expect(m.Spec.Galera.Enabled).To(BeTrue())
		g.Expect(m.Spec.Galera.Agent.SecurityContext).To(Equal(wantMariaDBContainerSecurityContext()))
		g.Expect(m.Spec.Galera.InitContainer).To(BeZero(),
			"the mariadb-operator defaults the init image only while the init container is zero")
	})

	t.Run("a defaulted init image gets the init context and keeps every live Galera field, then no Update", func(t *testing.T) {
		g := NewGomegaWithT(t)
		r, c, cp, updates := ensure(t, g, 3, ownedGaleraMariaDB("img:1"))
		g.Expect(*updates).To(Equal(1))
		live := getMariaDB(g, c, cp.Namespace)
		galera := live.Spec.Galera
		g.Expect(galera.InitContainer.SecurityContext).To(Equal(wantMariaDBContainerSecurityContext()))
		g.Expect(galera.InitContainer.Image).To(Equal("img:1"))
		g.Expect(galera.Agent.Port).To(Equal(int32(5555)), "spec.galera is updated in place")
		g.Expect(galera.SST).To(Equal(mariadbv1alpha1.SSTMariaBackup), "spec.galera is updated in place")
		g.Expect(galera.Enabled).To(BeTrue())

		_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(1), "a Galera cluster carrying its init context finds nothing to change")
		g.Expect(getMariaDB(g, c, cp.Namespace).ResourceVersion).To(Equal(live.ResourceVersion))
	})

	t.Run("an owned Galera MariaDB with a drifted agent context gets it back with one Update", func(t *testing.T) {
		g := NewGomegaWithT(t)
		seed := ownedGaleraMariaDB("img:1")
		seed.Spec.Galera.InitContainer.SecurityContext = wantMariaDBContainerSecurityContext()
		seed.Spec.Galera.Agent.SecurityContext = &mariadbv1alpha1.SecurityContext{AllowPrivilegeEscalation: ptr.To(true)}
		_, c, cp, updates := ensure(t, g, 3, seed)
		g.Expect(*updates).To(Equal(1))
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.Galera.Agent.SecurityContext).
			To(Equal(wantMariaDBContainerSecurityContext()))
	})

	t.Run("a fresh Galera MariaDB settles under the mariadb-operator defaulting", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ctx := context.Background()
		r, c, cp, updates := ensure(t, g, 3, nil)
		// The environment fields the mariadb-operator controller's SetDefaults
		// reads for a Galera MariaDB; the init image defaults to the operator's.
		env := &environment.OperatorEnv{
			MariadbOperatorImage: "mariadb-operator:test",
			RelatedMariadbImage:  "mariadb:test",
			MariadbGaleraLibPath: "/usr/lib/galera/libgalera_smm.so",
		}

		// The mariadb-operator controller defaults the created MariaDB.
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.SetDefaults(env)).To(Succeed())
		g.Expect(m.Spec.Galera.InitContainer.Image).To(Equal(env.MariadbOperatorImage))
		g.Expect(c.Update(ctx, m)).To(Succeed())
		defaulted := *updates

		// The next pass adds the init context beside the defaulted image.
		_, err := r.ensureMariaDB(ctx, c, cp, &cp.Spec.Infrastructure.Database, nil, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(defaulted+1), "the pass writes the init context once")
		live := getMariaDB(g, c, cp.Namespace)
		g.Expect(live.Spec.Galera.InitContainer.Image).To(Equal(env.MariadbOperatorImage))
		g.Expect(live.Spec.Galera.InitContainer.SecurityContext).To(Equal(wantMariaDBContainerSecurityContext()))
		g.Expect(live.Spec.Galera.Agent.SecurityContext).To(Equal(wantMariaDBContainerSecurityContext()))

		// Neither side has anything left to write.
		again := live.DeepCopy()
		g.Expect(again.SetDefaults(env)).To(Succeed())
		g.Expect(again.Spec).To(Equal(live.Spec), "the mariadb-operator finds nothing left to default")
		_, err = r.ensureMariaDB(ctx, c, cp, &cp.Spec.Infrastructure.Database, nil, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(defaulted+1), "a settled Galera cluster is not written again")
	})

	t.Run("an init image not yet defaulted is left alone and causes no Update", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, c, cp, updates := ensure(t, g, 3, ownedGaleraMariaDB(""))
		g.Expect(*updates).To(BeZero(), "an empty init image counts as matching")
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.Galera.InitContainer).To(BeZero())
	})

	t.Run("an owned MariaDB without contexts gets them with one Update, then none", func(t *testing.T) {
		g := NewGomegaWithT(t)
		size := resource.MustParse("512Mi")
		seed := &mariadbv1alpha1.MariaDB{
			ObjectMeta: metav1.ObjectMeta{Name: "openstack-db"},
			Spec: mariadbv1alpha1.MariaDBSpec{
				Replicas: 1,
				Galera:   &mariadbv1alpha1.Galera{Enabled: false},
				Storage:  mariadbv1alpha1.Storage{Size: &size},
			},
		}
		r, c, cp, updates := ensure(t, g, 1, seed)
		g.Expect(*updates).To(Equal(1))
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.PodSecurityContext).To(Equal(wantMariaDBPodSecurityContext()))
		g.Expect(m.Spec.SecurityContext).To(Equal(wantMariaDBContainerSecurityContext()))

		_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, nil, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(1), "a second pass finds nothing to change")
		g.Expect(getMariaDB(g, c, cp.Namespace).ResourceVersion).To(Equal(m.ResourceVersion))
	})

	for _, replicas := range []int32{1, 3} {
		t.Run(fmt.Sprintf("an owned MariaDB without spec.galera at %d replicas gets one", replicas), func(t *testing.T) {
			g := NewGomegaWithT(t)
			size := resource.MustParse("512Mi")
			seed := &mariadbv1alpha1.MariaDB{
				ObjectMeta: metav1.ObjectMeta{Name: "openstack-db"},
				Spec:       mariadbv1alpha1.MariaDBSpec{Replicas: replicas, Storage: mariadbv1alpha1.Storage{Size: &size}},
			}
			_, c, cp, updates := ensure(t, g, replicas, seed)
			g.Expect(*updates).To(Equal(1))
			m := getMariaDB(g, c, cp.Namespace)
			g.Expect(m.Spec.Galera).NotTo(BeNil())
			g.Expect(m.Spec.Galera.Enabled).To(Equal(replicas > 1))
			g.Expect(m.Spec.PodSecurityContext).To(Equal(wantMariaDBPodSecurityContext()))
		})
	}
}

// TestEnsureMariaDB_ApplierThreads pins the Galera applier thread count
// (spec.galera.replicaThreads) of the MariaDB a ControlPlane owns: the
// sizing's count on create and on every later pass, 1 when the sizing names
// none, and nothing at all on a single instance, which runs no Galera.
func TestEnsureMariaDB_ApplierThreads(t *testing.T) {
	threads := func(n int32) *c5c3v1alpha1.DatabaseSizingSpec {
		return &c5c3v1alpha1.DatabaseSizingSpec{ApplierThreads: ptr.To(n)}
	}
	// settledGalera is an owned Galera MariaDB that carries every security
	// context, the init context included, and n applier threads, so the count
	// is all a pass can find to change.
	settledGalera := func(n int) *mariadbv1alpha1.MariaDB {
		m := ownedGaleraMariaDB("img:1")
		m.Spec.Galera.InitContainer.SecurityContext = wantMariaDBContainerSecurityContext()
		m.Spec.Galera.ReplicaThreads = n
		return m
	}

	createTests := []struct {
		name        string
		replicas    int32
		sizing      *c5c3v1alpha1.DatabaseSizingSpec
		wantGalera  bool
		wantThreads int
	}{
		{name: "a Galera cluster takes the sizing's count", replicas: 3, sizing: threads(4), wantGalera: true, wantThreads: 4},
		{name: "a nil sizing gives a Galera cluster one thread", replicas: 3, wantGalera: true, wantThreads: 1},
		{
			name: "a sizing without applierThreads gives a Galera cluster one thread", replicas: 3,
			sizing: &c5c3v1alpha1.DatabaseSizingSpec{}, wantGalera: true, wantThreads: 1,
		},
		{
			name: "a count of 0 that bypassed admission gives a Galera cluster one thread", replicas: 3,
			sizing: threads(0), wantGalera: true, wantThreads: 1,
		},
		{name: "a single instance runs no Galera and gets no count", replicas: 1, sizing: threads(4), wantThreads: 0},
	}
	for _, tc := range createTests {
		t.Run("on create, "+tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			_, c, cp, _, pass := newEnsureMariaDBPass(t, g, tc.replicas, tc.sizing, nil, nil)
			_, err := pass()
			g.Expect(err).NotTo(HaveOccurred())
			galera := getMariaDB(g, c, cp.Namespace).Spec.Galera
			g.Expect(galera.Enabled).To(Equal(tc.wantGalera))
			g.Expect(galera.ReplicaThreads).To(Equal(tc.wantThreads))
			g.Expect(galera.InitContainer).To(BeZero(),
				"the mariadb-operator defaults the init image only while the init container is zero")
		})
	}

	t.Run("an owned Galera cluster at 1 thread takes the sizing's 4 with one Update, then none", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, c, cp, updates, pass := newEnsureMariaDBPass(t, g, 3, threads(4), settledGalera(1), nil)
		_, err := pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(1))
		live := getMariaDB(g, c, cp.Namespace)
		galera := live.Spec.Galera
		g.Expect(galera.ReplicaThreads).To(Equal(4))
		g.Expect(galera.Agent.Port).To(Equal(int32(5555)), "spec.galera is updated in place")
		g.Expect(galera.SST).To(Equal(mariadbv1alpha1.SSTMariaBackup), "spec.galera is updated in place")
		g.Expect(galera.InitContainer.Image).To(Equal("img:1"), "spec.galera is updated in place")

		_, err = pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(1), "a cluster at the sizing's count finds nothing to change")
		g.Expect(getMariaDB(g, c, cp.Namespace).ResourceVersion).To(Equal(live.ResourceVersion))
	})

	driftTests := []struct {
		name   string
		live   int
		sizing *c5c3v1alpha1.DatabaseSizingSpec
		want   int
	}{
		{name: "a hand-set 8 goes back to the sizing's 4", live: 8, sizing: threads(4), want: 4},
		{name: "a sizing without applierThreads takes a live 4 back to 1", live: 4, sizing: &c5c3v1alpha1.DatabaseSizingSpec{}, want: 1},
	}
	for _, tc := range driftTests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			_, c, cp, updates, pass := newEnsureMariaDBPass(t, g, 3, tc.sizing, settledGalera(tc.live), nil)
			_, err := pass()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(*updates).To(Equal(1))
			g.Expect(getMariaDB(g, c, cp.Namespace).Spec.Galera.ReplicaThreads).To(Equal(tc.want))
		})
	}

	t.Run("an owned single instance is not written for the sizing's count", func(t *testing.T) {
		g := NewGomegaWithT(t)
		size := resource.MustParse("512Mi")
		seed := &mariadbv1alpha1.MariaDB{
			ObjectMeta: metav1.ObjectMeta{Name: "openstack-db"},
			Spec: mariadbv1alpha1.MariaDBSpec{
				Replicas: 1,
				Galera:   &mariadbv1alpha1.Galera{Enabled: false},
				Storage:  mariadbv1alpha1.Storage{Size: &size},
			},
		}
		seed.Spec.PodSecurityContext = wantMariaDBPodSecurityContext()
		seed.Spec.SecurityContext = wantMariaDBContainerSecurityContext()
		_, c, cp, updates, pass := newEnsureMariaDBPass(t, g, 1, threads(4), seed, nil)
		_, err := pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(BeZero(), "a MariaDB without Galera has no appliers to size")
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.Galera.ReplicaThreads).To(BeZero())
	})

	t.Run("a fresh Galera MariaDB with 4 threads settles under the mariadb-operator defaulting", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ctx := context.Background()
		_, c, cp, updates, pass := newEnsureMariaDBPass(t, g, 3, threads(4), nil, nil)
		_, err := pass()
		g.Expect(err).NotTo(HaveOccurred())
		env := &environment.OperatorEnv{
			MariadbOperatorImage: "mariadb-operator:test",
			RelatedMariadbImage:  "mariadb:test",
			MariadbGaleraLibPath: "/usr/lib/galera/libgalera_smm.so",
		}

		// The mariadb-operator controller defaults the created MariaDB and
		// leaves a set count alone.
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.SetDefaults(env)).To(Succeed())
		g.Expect(m.Spec.Galera.ReplicaThreads).To(Equal(4), "the mariadb-operator defaults only a count of 0")
		g.Expect(c.Update(ctx, m)).To(Succeed())
		defaulted := *updates

		// The next pass writes the init context only.
		_, err = pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(defaulted+1), "the pass writes the init context once")
		live := getMariaDB(g, c, cp.Namespace)
		g.Expect(live.Spec.Galera.ReplicaThreads).To(Equal(4))

		// Neither side has anything left to write.
		again := live.DeepCopy()
		g.Expect(again.SetDefaults(env)).To(Succeed())
		g.Expect(again.Spec).To(Equal(live.Spec), "the mariadb-operator finds nothing left to default")
		_, err = pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(defaulted+1), "a settled Galera cluster is not written again")
	})

	t.Run("a conflict on an Update of the count alone is returned wrapped", func(t *testing.T) {
		g := NewGomegaWithT(t)
		conflict := apierrors.NewConflict(schema.GroupResource{Group: "k8s.mariadb.com", Resource: "mariadbs"},
			"openstack-db", errors.New("the object has been modified"))
		_, c, cp, updates, pass := newEnsureMariaDBPass(t, g, 3, threads(4), settledGalera(1), conflict)
		ready, err := pass()
		g.Expect(ready).To(BeFalse())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(HavePrefix(`updating owned MariaDB "openstack-db": `))
		g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "the conflict must stay visible to the caller")
		g.Expect(*updates).To(Equal(1))
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.Galera.ReplicaThreads).To(Equal(1), "a refused Update writes nothing")
	})
}

// TestEnsureMariaDB_MaxConnections pins the spec.myCnf a ControlPlane writes
// for the database connection limit of its sizing: the Standard limit on
// create, the sizing's limit over another my.cnf or none on an owned MariaDB
// with one Update and none after, nothing for a sizing without a limit, and
// nothing at all on a MariaDB the ControlPlane does not own.
func TestEnsureMariaDB_MaxConnections(t *testing.T) {
	const standardMyCnf = "[mariadb]\nmax_connections=1000\n"
	limit := func(n int32) *c5c3v1alpha1.DatabaseSizingSpec {
		return &c5c3v1alpha1.DatabaseSizingSpec{MaxConnections: ptr.To(n)}
	}
	// settledGalera is an owned Galera MariaDB that carries every security
	// context and one applier thread, so its my.cnf is all a pass can find to
	// change.
	settledGalera := func(myCnf *string) *mariadbv1alpha1.MariaDB {
		m := ownedGaleraMariaDB("img:1")
		m.Spec.Galera.InitContainer.SecurityContext = wantMariaDBContainerSecurityContext()
		m.Spec.MyCnf = myCnf
		return m
	}

	t.Run("Standard creates the MariaDB with max_connections 1000", func(t *testing.T) {
		g := NewGomegaWithT(t)
		standard := databaseSizing(c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileStandard))
		g.Expect(standard.MaxConnections).To(HaveValue(Equal(c5c3v1alpha1.StandardDatabaseMaxConnections)))
		_, c, cp, _, pass := newEnsureMariaDBPass(t, g, 3, standard, nil, nil)
		_, err := pass()
		g.Expect(err).NotTo(HaveOccurred())
		m := getMariaDB(g, c, cp.Namespace)
		g.Expect(m.Spec.MyCnf).To(HaveValue(Equal(standardMyCnf)))
		g.Expect(m.Spec.MyCnfConfigMapKeyRef).To(BeNil(), "the mariadb-operator defaults the ConfigMap reference")
	})

	t.Run("a sizing without a limit creates the MariaDB without a my.cnf", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, c, cp, _, pass := newEnsureMariaDBPass(t, g, 3, &c5c3v1alpha1.DatabaseSizingSpec{}, nil, nil)
		_, err := pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.MyCnf).To(BeNil())
	})

	t.Run("an owned MariaDB with another my.cnf takes the limit with one Update, then none", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, c, cp, updates, pass := newEnsureMariaDBPass(t, g, 3, limit(1000),
			settledGalera(ptr.To("[mariadb]\nmax_connections=151\n")), nil)
		_, err := pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(1))
		live := getMariaDB(g, c, cp.Namespace)
		g.Expect(live.Spec.MyCnf).To(HaveValue(Equal(standardMyCnf)))

		_, err = pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(1), "a MariaDB at the sizing's limit finds nothing to change")

		// The mariadb-operator fills the ConfigMap reference it renders the
		// my.cnf into; the next pass leaves it alone and writes nothing.
		live = getMariaDB(g, c, cp.Namespace)
		live.Spec.MyCnfConfigMapKeyRef = &mariadbv1alpha1.ConfigMapKeySelector{
			LocalObjectReference: mariadbv1alpha1.LocalObjectReference{Name: "openstack-db-config"},
			Key:                  "my.cnf",
		}
		g.Expect(c.Update(context.Background(), live)).To(Succeed())
		defaulted := *updates
		_, err = pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(*updates).To(Equal(defaulted), "the defaulted ConfigMap reference is no drift")
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.MyCnfConfigMapKeyRef.Name).To(Equal("openstack-db-config"))
	})

	// A released c5c3-operator created every owned MariaDB without a my.cnf.
	// Both topologies take the limit on the upgrade with one Update and none
	// after: a Galera cluster, and a single instance. Each seed is first shown
	// settled, so the my.cnf alone triggers the Update.
	for _, tc := range []struct {
		name     string
		replicas int32
		seed     func() *mariadbv1alpha1.MariaDB
	}{
		{name: "an owned Galera MariaDB", replicas: 3, seed: func() *mariadbv1alpha1.MariaDB {
			return settledGalera(nil)
		}},
		{name: "an owned single-instance MariaDB", replicas: 1, seed: func() *mariadbv1alpha1.MariaDB {
			size := resource.MustParse("512Mi")
			m := &mariadbv1alpha1.MariaDB{
				ObjectMeta: metav1.ObjectMeta{Name: "openstack-db"},
				Spec: mariadbv1alpha1.MariaDBSpec{
					Replicas: 1,
					Galera:   &mariadbv1alpha1.Galera{Enabled: false},
					Storage:  mariadbv1alpha1.Storage{Size: &size},
				},
			}
			m.Spec.PodSecurityContext = wantMariaDBPodSecurityContext()
			m.Spec.SecurityContext = wantMariaDBContainerSecurityContext()
			return m
		}},
	} {
		t.Run(tc.name+" without a my.cnf takes the limit with one Update, then none", func(t *testing.T) {
			g := NewGomegaWithT(t)
			_, _, _, settled, pass := newEnsureMariaDBPass(t, g, tc.replicas, &c5c3v1alpha1.DatabaseSizingSpec{}, tc.seed(), nil)
			_, err := pass()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(*settled).To(BeZero(), "the seed has nothing but its my.cnf left to change")

			_, c, cp, updates, pass := newEnsureMariaDBPass(t, g, tc.replicas, limit(1000), tc.seed(), nil)
			_, err = pass()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(*updates).To(Equal(1))
			g.Expect(getMariaDB(g, c, cp.Namespace).Spec.MyCnf).To(HaveValue(Equal(standardMyCnf)))

			_, err = pass()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(*updates).To(Equal(1), "a MariaDB at the sizing's limit finds nothing to change")
		})
	}

	for _, tc := range []struct {
		name   string
		sizing *c5c3v1alpha1.DatabaseSizingSpec
	}{
		{name: "a nil sizing"},
		{name: "a sizing without a limit", sizing: &c5c3v1alpha1.DatabaseSizingSpec{}},
	} {
		t.Run(tc.name+" leaves the my.cnf of an owned MariaDB as it is", func(t *testing.T) {
			g := NewGomegaWithT(t)
			own := "[mariadb]\nmax_connections=500\n"
			_, c, cp, updates, pass := newEnsureMariaDBPass(t, g, 3, tc.sizing, settledGalera(ptr.To(own)), nil)
			_, err := pass()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(*updates).To(BeZero())
			g.Expect(getMariaDB(g, c, cp.Namespace).Spec.MyCnf).To(HaveValue(Equal(own)))
		})
	}

	t.Run("a MariaDB the ControlPlane does not own is not written", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		cp.Spec.Infrastructure.Database.Replicas = 3
		foreign := settledGalera(ptr.To("[mariadb]\nmax_connections=151\n"))
		foreign.Namespace = cp.Namespace
		updates := 0
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, foreign).
			WithInterceptorFuncs(mariadbUpdateInterceptor(&updates, nil)).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}
		_, err := r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, limit(1000), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(updates).To(BeZero())
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.MyCnf).To(HaveValue(Equal("[mariadb]\nmax_connections=151\n")))
	})

	t.Run("a failed Update is returned wrapped and the next pass writes the limit", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cause := errors.New("update rejected")
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		cp.Spec.Infrastructure.Database.Replicas = 3
		seed := settledGalera(ptr.To("[mariadb]\nmax_connections=151\n"))
		seed.Namespace = cp.Namespace
		g.Expect(controllerutil.SetControllerReference(cp, seed, s)).To(Succeed())
		fail := true
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*mariadbv1alpha1.MariaDB); ok && fail {
						return cause
					}
					return cl.Update(ctx, obj, opts...)
				},
			}).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}
		pass := func() (bool, error) {
			return r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, limit(1000), cp.Namespace)
		}
		_, err := pass()
		g.Expect(err).To(MatchError(cause))
		g.Expect(err.Error()).To(Equal(`updating owned MariaDB "openstack-db": update rejected`))
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.MyCnf).To(HaveValue(Equal("[mariadb]\nmax_connections=151\n")))

		fail = false
		_, err = pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.MyCnf).To(HaveValue(Equal(standardMyCnf)))
	})

	t.Run("a failed create is returned wrapped and the next pass creates the limit", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cause := errors.New("create rejected")
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		cp.Spec.Infrastructure.Database.Replicas = 3
		fail := true
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*mariadbv1alpha1.MariaDB); ok && fail {
						return cause
					}
					return cl.Create(ctx, obj, opts...)
				},
			}).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}
		pass := func() (bool, error) {
			return r.ensureMariaDB(context.Background(), c, cp, &cp.Spec.Infrastructure.Database, limit(1000), cp.Namespace)
		}
		_, err := pass()
		g.Expect(err).To(MatchError(cause))
		g.Expect(err.Error()).To(Equal(`creating MariaDB "openstack-db": create rejected`))

		fail = false
		_, err = pass()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getMariaDB(g, c, cp.Namespace).Spec.MyCnf).To(HaveValue(Equal(standardMyCnf)))
	})
}

// TestReconcileInfrastructure_OwnedMariaDBUpdateErrorSurfacesMariaDBError
// verifies a rejected re-assertion of the security contexts on an owned
// MariaDB reaches the ControlPlane: the pass returns the error and
// InfrastructureReady turns False with reason MariaDBError.
func TestReconcileInfrastructure_OwnedMariaDBUpdateErrorSurfacesMariaDBError(t *testing.T) {
	g := NewGomegaWithT(t)
	s := infraTestScheme(t)
	cp := managedInfraControlPlane()
	sentinel := errors.New("update rejected")

	size := resource.MustParse("512Mi")
	owned := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "openstack-db", Namespace: cp.Namespace},
		Spec: mariadbv1alpha1.MariaDBSpec{
			Replicas: infraMariaDBReplicasDefault,
			Galera:   &mariadbv1alpha1.Galera{Enabled: true},
			Storage:  mariadbv1alpha1.Storage{Size: &size},
		},
	}
	g.Expect(controllerutil.SetControllerReference(cp, owned, s)).To(Succeed())
	updates := 0
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, owned).
		WithInterceptorFuncs(mariadbUpdateInterceptor(&updates, sentinel)).Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	res, err := r.reconcileInfrastructure(context.Background(), cp)
	g.Expect(errors.Is(err, sentinel)).To(BeTrue(), "the Update error must reach the caller for backoff")
	g.Expect(err.Error()).To(ContainSubstring(`updating owned MariaDB "openstack-db": update rejected`))
	g.Expect(res).To(Equal(ctrl.Result{}))
	g.Expect(updates).To(Equal(1))

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeInfrastructureReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("MariaDBError"))
	g.Expect(cond.Message).To(ContainSubstring(`updating owned MariaDB "openstack-db": update rejected`))
}

// wantMemcachedSecurity is the spec.security the restricted profile admits a
// Memcached pod with, spelled out apart from the production helper.
func wantMemcachedSecurity() map[string]interface{} {
	return map[string]interface{}{
		"podSecurityContext": map[string]interface{}{
			"runAsNonRoot":   true,
			"runAsUser":      int64(11211),
			"runAsGroup":     int64(11211),
			"seccompProfile": map[string]interface{}{"type": "RuntimeDefault"},
		},
		"containerSecurityContext": map[string]interface{}{
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]interface{}{"drop": []interface{}{"ALL"}},
		},
	}
}

// TestEnsureMemcached_RestrictedSecurity pins the restricted security contexts
// on the Memcached a ControlPlane owns: written on create, and added to an owned
// cache with one Update that leaves every other spec.security key in place.
func TestEnsureMemcached_RestrictedSecurity(t *testing.T) {
	security := func(g Gomega, u *unstructured.Unstructured) map[string]interface{} {
		m, found, err := unstructured.NestedMap(u.Object, "spec", "security")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue(), "spec.security must be set")
		return m
	}

	t.Run("a fresh Memcached carries both contexts", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		u, _, _ := getMemcached(g, c, cp.Namespace)
		g.Expect(security(g, u)).To(Equal(wantMemcachedSecurity()))
	})

	for _, tc := range []struct {
		name string
		seed map[string]interface{}
		want map[string]interface{}
	}{
		{name: "no spec.security", want: wantMemcachedSecurity()},
		{
			name: "spec.security holding sasl",
			seed: map[string]interface{}{"sasl": map[string]interface{}{"enabled": true}},
			want: func() map[string]interface{} {
				w := wantMemcachedSecurity()
				w["sasl"] = map[string]interface{}{"enabled": true}
				return w
			}(),
		},
		{
			name: "a drifted containerSecurityContext",
			seed: func() map[string]interface{} {
				w := wantMemcachedSecurity()
				w["containerSecurityContext"] = map[string]interface{}{"allowPrivilegeEscalation": true}
				return w
			}(),
			want: wantMemcachedSecurity(),
		},
	} {
		t.Run("an owned Memcached with "+tc.name+" gets both contexts with one Update", func(t *testing.T) {
			g := NewGomegaWithT(t)
			s := infraTestScheme(t)
			cp := splitNamespaceControlPlane() // Cache.Replicas = 3

			seed := seedMemcached("identity", controlPlaneChildLabels(cp), ptr.To(int64(3)))
			if tc.seed != nil {
				g.Expect(unstructured.SetNestedMap(seed.Object, tc.seed, "spec", "security")).To(Succeed())
			}
			updates := 0
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, seed).
				WithInterceptorFuncs(memcachedUpdateInterceptor(&updates, nil)).Build()
			r := &ControlPlaneReconciler{Client: c, Scheme: s}

			_, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, "identity")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(updates).To(Equal(1))
			u, _, _ := getMemcached(g, c, "identity")
			g.Expect(security(g, u)).To(Equal(tc.want))
		})
	}
}

func TestEnsureMemcached_Sizing(t *testing.T) {
	memcachedResources := func(g Gomega, u *unstructured.Unstructured) (map[string]interface{}, bool) {
		m, found, err := unstructured.NestedMap(u.Object, "spec", "resources")
		g.Expect(err).NotTo(HaveOccurred())
		return m, found
	}

	t.Run("writes and re-asserts spec.resources, removes it when unset", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane()
		cp.Spec.Infrastructure.Cache.Replicas = 0
		updates := 0
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).
			WithInterceptorFuncs(memcachedUpdateInterceptor(&updates, nil)).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}
		minimal := c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileMinimal).Cache

		_, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, minimal, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		u, replicas, _ := getMemcached(g, c, cp.Namespace)
		g.Expect(replicas).To(Equal(int64(1)), "an unset count follows the sizing")
		res, found := memcachedResources(g, u)
		g.Expect(found).To(BeTrue())
		g.Expect(res).To(HaveKeyWithValue("limits", map[string]interface{}{"memory": "96Mi"}))
		// Placement is never written: the Memcached CRD has none.
		g.Expect(u.Object["spec"]).NotTo(HaveKey("nodeSelector"))
		g.Expect(u.Object["spec"]).NotTo(HaveKey("tolerations"))
		g.Expect(u.Object["spec"]).NotTo(HaveKey("priorityClassName"))

		// Drift on the owned cache is corrected with one Update.
		g.Expect(unstructured.SetNestedField(u.Object, "64Mi", "spec", "resources", "limits", "memory")).To(Succeed())
		g.Expect(c.Update(context.Background(), u)).To(Succeed())
		updates = 0
		_, err = r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, minimal, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(updates).To(Equal(1))
		u, _, _ = getMemcached(g, c, cp.Namespace)
		res, _ = memcachedResources(g, u)
		g.Expect(res).To(HaveKeyWithValue("limits", map[string]interface{}{"memory": "96Mi"}))

		// A sizing without resources removes them; a zero count floors to 3.
		_, err = r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache, nil, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		u, replicas, _ = getMemcached(g, c, cp.Namespace)
		g.Expect(replicas).To(Equal(int64(infraMemcachedReplicasDefault)))
		_, found = memcachedResources(g, u)
		g.Expect(found).To(BeFalse())
	})

	t.Run("an explicit count wins over the sizing", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedInfraControlPlane() // cache.replicas 3
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureMemcached(context.Background(), c, cp, &cp.Spec.Infrastructure.Cache,
			c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileMinimal).Cache, cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		_, replicas, _ := getMemcached(g, c, cp.Namespace)
		g.Expect(replicas).To(Equal(int64(3)))
	})
}

func TestEnsureRabbitMQ_Sizing(t *testing.T) {
	getBus := func(g Gomega, c client.Client, cp *c5c3v1alpha1.ControlPlane) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(messaging.RabbitmqClusterGVK)
		g.Expect(c.Get(context.Background(), types.NamespacedName{
			Name: "openstack-rabbitmq", Namespace: cp.Namespace,
		}, u)).To(Succeed())
		return u
	}

	t.Run("writes resources, tolerations and the override pod spec", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedMessagingControlPlane()
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}
		sizing := minimalWithPlacement()
		sizing.Tolerations = []corev1.Toleration{{Key: "infra", Operator: corev1.TolerationOpExists}}

		_, err := r.ensureRabbitMQ(context.Background(), c, cp, cp.Spec.Infrastructure.Messaging,
			messagingSizing(sizing), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		u := getBus(g, c, cp)
		memory, _, _ := unstructured.NestedString(u.Object, "spec", "resources", "limits", "memory")
		g.Expect(memory).To(Equal("1Gi"))
		tolerations, _, _ := unstructured.NestedSlice(u.Object, "spec", "tolerations")
		g.Expect(tolerations).To(ConsistOf(map[string]interface{}{"key": "infra", "operator": "Exists"}))
		podSpec, found, _ := unstructured.NestedMap(u.Object, "spec", "override", "statefulSet", "spec", "template", "spec")
		g.Expect(found).To(BeTrue())
		g.Expect(podSpec).To(Equal(map[string]interface{}{
			"containers":        []interface{}{},
			"nodeSelector":      map[string]interface{}{"pool": "infra"},
			"priorityClassName": "infra-critical",
		}))
	})

	t.Run("no node selector and no priority class write no override", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedMessagingControlPlane()
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureRabbitMQ(context.Background(), c, cp, cp.Spec.Infrastructure.Messaging,
			messagingSizing(c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileMinimal)), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		u := getBus(g, c, cp)
		_, found, _ := unstructured.NestedMap(u.Object, "spec", "override")
		g.Expect(found).To(BeFalse())
		_, found, _ = unstructured.NestedSlice(u.Object, "spec", "tolerations")
		g.Expect(found).To(BeFalse())
	})

	t.Run("the operator's default resources count as unset", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedMessagingControlPlane()
		owned := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, nil)
		g.Expect(unstructured.SetNestedMap(owned.Object, map[string]interface{}{
			"requests": map[string]interface{}{"cpu": "1000m", "memory": "2Gi"},
			"limits":   map[string]interface{}{"cpu": "2000m", "memory": "2Gi"},
		}, "spec", "resources")).To(Succeed())
		g.Expect(controllerutil.SetControllerReference(cp, owned, s)).To(Succeed())
		updates := 0
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, owned).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					updates++
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureRabbitMQ(context.Background(), c, cp, cp.Spec.Infrastructure.Messaging,
			messagingSizing(c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileStandard)), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(updates).To(BeZero(), "a Standard bus at the CRD default must not be rewritten on every pass")
	})

	t.Run("a Minimal-to-Standard switch grows the bus in place", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedMessagingControlPlane()
		cp.Spec.Infrastructure.Messaging.Replicas = 0
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureRabbitMQ(context.Background(), c, cp, cp.Spec.Infrastructure.Messaging,
			messagingSizing(c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileMinimal)), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		replicas, _, _ := unstructured.NestedInt64(getBus(g, c, cp).Object, "spec", "replicas")
		g.Expect(replicas).To(Equal(int64(1)))

		_, err = r.ensureRabbitMQ(context.Background(), c, cp, cp.Spec.Infrastructure.Messaging,
			messagingSizing(c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileStandard)), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		u := getBus(g, c, cp)
		g.Expect(u.GetDeletionTimestamp()).To(BeNil(), "a grow is an in-place Update")
		replicas, _, _ = unstructured.NestedInt64(u.Object, "spec", "replicas")
		g.Expect(replicas).To(Equal(int64(3)))
		_, found, _ := unstructured.NestedMap(u.Object, "spec", "resources")
		g.Expect(found).To(BeFalse(), "Standard sets no resources, so the Minimal ones are removed")
	})

	t.Run("an owned Minimal bus at the old 512Mi figure is raised to 1Gi in place", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedMessagingControlPlane()
		cp.Spec.Infrastructure.Messaging.Replicas = 0
		owned := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, nil)
		g.Expect(unstructured.SetNestedField(owned.Object, int64(1), "spec", "replicas")).To(Succeed())
		g.Expect(unstructured.SetNestedMap(owned.Object, map[string]interface{}{
			"requests": map[string]interface{}{"cpu": "815m", "memory": "512Mi"},
			"limits":   map[string]interface{}{"memory": "512Mi"},
		}, "spec", "resources")).To(Succeed())
		g.Expect(controllerutil.SetControllerReference(cp, owned, s)).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, owned).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureRabbitMQ(context.Background(), c, cp, cp.Spec.Infrastructure.Messaging,
			messagingSizing(c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileMinimal)), cp.Namespace)
		g.Expect(err).NotTo(HaveOccurred())
		u := getBus(g, c, cp)
		g.Expect(u.GetDeletionTimestamp()).To(BeNil(), "a memory raise is an in-place Update")
		res, _, _ := unstructured.NestedMap(u.Object, "spec", "resources")
		g.Expect(res).To(Equal(map[string]interface{}{
			"requests": map[string]interface{}{"cpu": "815m", "memory": "1Gi"},
			"limits":   map[string]interface{}{"memory": "1Gi"},
		}))
	})

	t.Run("a Standard-to-Minimal switch without the opt-in refuses the shrink", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := infraTestScheme(t)
		cp := managedMessagingControlPlane()
		cp.Spec.Infrastructure.Messaging.Replicas = 0
		owned := rabbitmqWithConditions("openstack-rabbitmq", cp.Namespace, nil)
		g.Expect(unstructured.SetNestedField(owned.Object, int64(3), "spec", "replicas")).To(Succeed())
		g.Expect(controllerutil.SetControllerReference(cp, owned, s)).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp, owned).Build()
		r := &ControlPlaneReconciler{Client: c, Scheme: s}

		_, err := r.ensureRabbitMQ(context.Background(), c, cp, cp.Spec.Infrastructure.Messaging,
			messagingSizing(c5c3v1alpha1.BuiltinSizing(c5c3v1alpha1.SizingProfileMinimal)), cp.Namespace)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring(messagingRecreateAllowedAnnotation))
		replicas, _, _ := unstructured.NestedInt64(getBus(g, c, cp).Object, "spec", "replicas")
		g.Expect(replicas).To(Equal(int64(3)))
	})
}
